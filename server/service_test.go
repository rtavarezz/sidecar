package server

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/AnomalyFi/anchor/common"
	"github.com/AnomalyFi/anchor/server/mocks"
	"github.com/AnomalyFi/hypersdk/codec"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/flashbots/go-boost-utils/bls"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const testChainID = "0x96"

type testBackend struct {
	boost     *BoostService
	managerSk *bls.SecretKey
	mockSeq   *mocks.MockISeqClient
}

// newTestBackend creates a new backend, initializes mock relays, registers them and return the instance
func newTestBackend(t *testing.T) *testBackend {
	t.Helper()

	sk, pk, err := bls.GenerateNewKeypair()
	require.NoError(t, err)
	backend := testBackend{
		managerSk: sk,
	}

	pkBytes := pk.Bytes()

	opts := BoostServiceOpts{
		Log:           testLog,
		ListenAddr:    "localhost:12345",
		ArcadiaUrl:    "localhost:9090",
		ChainID:       "0x96",
		ManagerPubkey: hexutil.Encode(pkBytes[:]),

		Mocking: true,
	}
	service, err := NewBoostService(opts)
	require.NoError(t, err)

	mockSeqCli := mocks.NewMockISeqClient(t)
	service.seq = mockSeqCli

	backend.boost = service
	backend.mockSeq = mockSeqCli
	return &backend
}

func (be *testBackend) request(t *testing.T, method, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	var err error

	var sigStr string
	switch path {
	case pathOptOutRollup:
		fallthrough
	case pathRegisterRollup:
		sig := managerSign(t, be.managerSk, payload)
		sigBytes := sig.Bytes()
		fmt.Printf("sig: %s\n", hexutil.Encode(sigBytes[:]))
		sigStr = hexutil.Encode(sigBytes[:])
	default:
	}

	if payload == nil {
		req, err = http.NewRequest(method, path, bytes.NewReader(nil))
	} else {
		payloadBytes, err2 := json.Marshal(payload)
		require.NoError(t, err2)
		req, err = http.NewRequest(method, path, bytes.NewReader(payloadBytes))
	}

	require.NoError(t, err)
	req.Header.Set(MANAGER_SIG, sigStr)
	rr := httptest.NewRecorder()
	be.boost.getRouter().ServeHTTP(rr, req)
	return rr
}

func TestRegisterRollup(t *testing.T) {
	randomID := ids.GenerateTestID()
	feeRecipient := codec.CreateAddress(1, randomID)

	_, seqPubkey, err := bls.GenerateNewKeypair()
	require.NoError(t, err)
	seqPubkeyBytes := seqPubkey.Bytes()

	chainID, err := hexutil.DecodeBig(testChainID)
	require.NoError(t, err)
	namespace := make([]byte, 8)
	binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

	regReq := common.RollupRegistration{
		FeeReceipient:   feeRecipient,
		SequencerPubkey: seqPubkeyBytes[:],
		Namespace:       namespace,
	}

	backend := newTestBackend(t)
	testTxID := ids.GenerateTestID()
	backend.mockSeq.EXPECT().RegisterRollup(mock.Anything, &regReq).Return(testTxID, nil)

	rr := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
	fmt.Printf("resp: %s\n", rr.Body.String())
	require.Equal(t, http.StatusOK, rr.Code)

	regResp := new(common.RollupRegistrationResponse)
	err = json.NewDecoder(rr.Body).Decode(regResp)
	require.NoError(t, err)
	require.Equal(t, regResp.TxID, testTxID)
}

func TestOptoutRollup(t *testing.T) {
	randomID := ids.GenerateTestID()
	feeRecipient := codec.CreateAddress(1, randomID)

	_, seqPubkey, err := bls.GenerateNewKeypair()
	require.NoError(t, err)
	seqPubkeyBytes := seqPubkey.Bytes()

	chainID, err := hexutil.DecodeBig(testChainID)
	require.NoError(t, err)
	namespace := make([]byte, 8)
	binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

	// 1. first register
	regReq := common.RollupRegistration{
		FeeReceipient:   feeRecipient,
		SequencerPubkey: seqPubkeyBytes[:],
		Namespace:       namespace,
	}

	backend := newTestBackend(t)
	testTxID := ids.GenerateTestID()
	backend.mockSeq.EXPECT().RegisterRollup(mock.Anything, &regReq).Return(testTxID, nil)

	rr := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
	require.Equal(t, http.StatusOK, rr.Code)

	regResp := new(common.RollupRegistrationResponse)
	err = json.NewDecoder(rr.Body).Decode(regResp)
	require.NoError(t, err)
	require.Equal(t, regResp.TxID, testTxID)

	// 2. try exit wrong namespace
	optOutReq := common.RollupOptOut{
		Namespace: make([]byte, 8),
	}
	_, err = rand.Read(optOutReq.Namespace)
	require.NoError(t, err)

	rr1 := backend.request(t, http.MethodPost, pathOptOutRollup, optOutReq)
	require.Equal(t, http.StatusBadRequest, rr1.Code)

	// 3. exit with correct namespace
	optOutReq1 := common.RollupOptOut{
		Namespace: namespace,
	}
	optOutTxID := ids.GenerateTestID()
	optOutEpoch := uint64(100)
	backend.mockSeq.EXPECT().OptOutRollup(mock.Anything, backend.boost.registrationInfo).Return(optOutTxID, optOutEpoch, nil)

	rr2 := backend.request(t, http.MethodPost, pathOptOutRollup, optOutReq1)
	require.Equal(t, http.StatusOK, rr2.Code)

	optOutResp := new(common.RollupOptOutResponse)
	err = json.NewDecoder(rr2.Body).Decode(optOutResp)
	require.NoError(t, err)

	require.Equal(t, optOutTxID, optOutResp.TxID)
	require.Equal(t, optOutEpoch, optOutResp.Epoch)
}

func TestGetPayload(t *testing.T) {
	randomID := ids.GenerateTestID()
	feeRecipient := codec.CreateAddress(1, randomID)

	_, seqPubkey, err := bls.GenerateNewKeypair()
	require.NoError(t, err)
	seqPubkeyBytes := seqPubkey.Bytes()

	chainID, err := hexutil.DecodeBig(testChainID)
	require.NoError(t, err)
	namespace := make([]byte, 8)
	binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

	// 1. try get payload without registration
	backend := newTestBackend(t)
	backend.mockSeq.EXPECT().CurrentEpoch().Return(uint64(1))
	getPayloadReq := common.GetPayloadRequest{
		ChainID:     testChainID,
		BlockNumber: 100,
	}
	rr := backend.request(t, http.MethodPost, pathGetPayload, getPayloadReq)
	require.Equal(t, http.StatusTooEarly, rr.Code)

	// 2. first register
	regReq := common.RollupRegistration{
		FeeReceipient:   feeRecipient,
		SequencerPubkey: seqPubkeyBytes[:],
		Namespace:       namespace,
	}
	testTxID := ids.GenerateTestID()
	backend.mockSeq.EXPECT().RegisterRollup(mock.Anything, &regReq).Return(testTxID, nil)

	rr1 := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
	require.Equal(t, http.StatusOK, rr1.Code)

	regResp := new(common.RollupRegistrationResponse)
	err = json.NewDecoder(rr1.Body).Decode(regResp)
	require.NoError(t, err)
	require.Equal(t, regResp.TxID, testTxID)

	// 3. registered then get payload
	getPayloadReq1 := common.GetPayloadRequest{
		ChainID:     testChainID,
		BlockNumber: 100,
	}
	rr2 := backend.request(t, http.MethodPost, pathGetPayload, getPayloadReq1)
	require.Equal(t, http.StatusOK, rr2.Code)
}

func managerSign(t *testing.T, sk *bls.SecretKey, payload any) *bls.Signature {
	payloadBytes, err := json.Marshal(payload)
	require.NoError(t, err)
	return bls.Sign(sk, payloadBytes)
}
