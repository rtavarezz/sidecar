package server

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/AnomalyFi/anchor/arcadia"
	marcadia "github.com/AnomalyFi/anchor/arcadia/mocks"
	"github.com/AnomalyFi/anchor/common"
	mseq "github.com/AnomalyFi/anchor/server/mocks"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/flashbots/go-boost-utils/bls"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

const testChainID = "0x96"

type testBackend struct {
	boost          *BoostService
	managerSk      *bls.SecretKey
	mockSeq        *mseq.MockISeqClient
	mockArcadiaCli *marcadia.MockIArcadiaClient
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

	testLog.Logger.SetLevel(logrus.DebugLevel)

	opts := BoostServiceOpts{
		Log:           testLog,
		ListenAddr:    "localhost:12345",
		ArcadiaURL:    "localhost:9090",
		ChainID:       "0x96",
		ManagerPubkey: hexutil.Encode(pkBytes[:]),

		Mocking: true,
	}
	service, err := NewBoostService(opts)
	require.NoError(t, err)

	mockSeqCli := mseq.NewMockISeqClient(t)
	mockArcadiaCli := marcadia.NewMockIArcadiaClient(t)

	service.seq = mockSeqCli
	service.arcadiaClient = mockArcadiaCli

	backend.boost = service
	backend.mockSeq = mockSeqCli
	backend.mockArcadiaCli = mockArcadiaCli
	return &backend
}

func (be *testBackend) request(t *testing.T, method, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	var err error

	var sigStr string
	var rollupSigStr string
	switch path {
	case pathOptOutRollup:
		fallthrough
	case pathRegisterRollup:
		sig := managerSign(t, be.managerSk, payload)
		sigBytes := sig.Bytes()
		fmt.Printf("sig: %s\n", hexutil.Encode(sigBytes[:]))
		sigStr = hexutil.Encode(sigBytes[:])
	case pathGetPayload:
		rollupSig := rollupSign(t, be.managerSk, payload)
		rollupSigBytes := rollupSig.Bytes()
		rollupSigStr = hexutil.Encode(rollupSigBytes[:])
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
	req.Header.Set(common.HEADER_ROLLUP_SIG, rollupSigStr)
	rr := httptest.NewRecorder()
	be.boost.getRouter().ServeHTTP(rr, req)
	return rr
}

func TestRegisterRollup(t *testing.T) {
	t.Run("register with epoch > current epoch + 2", func(t *testing.T) {
		_, seqPubkey, err := bls.GenerateNewKeypair()
		require.NoError(t, err)
		seqPubkeyBytes := seqPubkey.Bytes()

		chainID, err := hexutil.DecodeBig(testChainID)
		require.NoError(t, err)
		namespace := make([]byte, 8)
		binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

		regReq := arcadia.RegisterRollup{
			SequencerPubkey: seqPubkeyBytes[:],
			Namespace:       namespace,
			Epoch:           10,
		}

		backend := newTestBackend(t)
		backend.mockSeq.EXPECT().Pubkey().Return(seqPubkeyBytes[:])
		backend.mockSeq.EXPECT().CurrentEpoch().Return(8)
		backend.mockArcadiaCli.EXPECT().RegisterRollup(&regReq).Return(true, nil)

		rr := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
		fmt.Printf("resp: %s\n", rr.Body.String())
		require.Equal(t, http.StatusOK, rr.Code)

		regResp := new(common.RollupRegistrationResponse)
		err = json.NewDecoder(rr.Body).Decode(regResp)
		require.NoError(t, err)
		require.True(t, regResp.Success)
		require.Equal(t, regReq.Epoch, regResp.Epoch)
	})

	t.Run("register with epoch < current epoch + 2", func(t *testing.T) {
		_, seqPubkey, err := bls.GenerateNewKeypair()
		require.NoError(t, err)
		seqPubkeyBytes := seqPubkey.Bytes()

		chainID, err := hexutil.DecodeBig(testChainID)
		require.NoError(t, err)
		namespace := make([]byte, 8)
		binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

		regReq := arcadia.RegisterRollup{
			SequencerPubkey: seqPubkeyBytes[:],
			Namespace:       namespace,
			Epoch:           9,
		}

		backend := newTestBackend(t)
		backend.mockSeq.EXPECT().Pubkey().Return(seqPubkeyBytes[:])
		backend.mockSeq.EXPECT().CurrentEpoch().Return(8)

		expectedReq := regReq
		expectedReq.Epoch = 10
		backend.mockArcadiaCli.EXPECT().RegisterRollup(&expectedReq).Return(true, nil)

		rr := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
		fmt.Printf("resp: %s\n", rr.Body.String())
		require.Equal(t, http.StatusOK, rr.Code)

		regResp := new(common.RollupRegistrationResponse)
		err = json.NewDecoder(rr.Body).Decode(regResp)
		require.NoError(t, err)
		require.True(t, regResp.Success)
		require.Equal(t, expectedReq.Epoch, regResp.Epoch)
	})
}

func TestOptoutRollup(t *testing.T) {
	_, seqPubkey, err := bls.GenerateNewKeypair()
	require.NoError(t, err)
	seqPubkeyBytes := seqPubkey.Bytes()

	chainID, err := hexutil.DecodeBig(testChainID)
	require.NoError(t, err)
	namespace := make([]byte, 8)
	binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

	regReq := arcadia.RegisterRollup{
		SequencerPubkey: seqPubkeyBytes[:],
		Namespace:       namespace,
		Epoch:           10,
	}

	backend := newTestBackend(t)
	backend.mockSeq.EXPECT().Pubkey().Return(seqPubkeyBytes[:])
	backend.mockSeq.EXPECT().CurrentEpoch().Return(8)
	backend.mockArcadiaCli.EXPECT().RegisterRollup(&regReq).Return(true, nil)

	rr := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
	fmt.Printf("resp: %s\n", rr.Body.String())
	require.Equal(t, http.StatusOK, rr.Code)

	regResp := new(common.RollupRegistrationResponse)
	err = json.NewDecoder(rr.Body).Decode(regResp)
	require.NoError(t, err)
	require.True(t, regResp.Success)
}

func TestGetPayload(t *testing.T) {
	_, seqPubkey, err := bls.GenerateNewKeypair()
	require.NoError(t, err)
	seqPubkeyBytes := seqPubkey.Bytes()

	chainID, err := hexutil.DecodeBig(testChainID)
	require.NoError(t, err)
	namespace := make([]byte, 8)
	binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

	// 1. try get payload without registration
	backend := newTestBackend(t)
	backend.mockSeq.EXPECT().CurrentEpoch().Once().Return(uint64(1))
	getPayloadReq := arcadia.GetPayloadRequest{
		ChainID:     testChainID,
		BlockNumber: 100,
	}
	rr := backend.request(t, http.MethodPost, pathGetPayload, getPayloadReq)
	require.Equal(t, http.StatusTooEarly, rr.Code)

	// 2. first register
	regReq := arcadia.RegisterRollup{
		SequencerPubkey: seqPubkeyBytes[:],
		Namespace:       namespace,
		Epoch:           10,
	}

	backend.mockSeq.EXPECT().CurrentEpoch().Once().Return(uint64(8))
	backend.mockSeq.EXPECT().Pubkey().Return(seqPubkeyBytes[:])
	backend.mockArcadiaCli.EXPECT().RegisterRollup(&regReq).Return(true, nil)

	rr1 := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
	require.Equal(t, http.StatusOK, rr1.Code)

	regResp := new(common.RollupRegistrationResponse)
	err = json.NewDecoder(rr1.Body).Decode(regResp)
	require.NoError(t, err)
	require.True(t, regResp.Success)
	require.Equal(t, regReq.Epoch, regResp.Epoch)

	// 3. registered then get payload
	getPayloadReq1 := arcadia.GetPayloadRequest{
		ChainID:     testChainID,
		BlockNumber: 100,
	}
	backend.mockSeq.EXPECT().CurrentEpoch().Once().Return(uint64(10))
	backend.mockArcadiaCli.EXPECT().GetPayload(&getPayloadReq1).Return(&arcadia.GetPayloadResponse{
		Transactions: nil,
	}, nil)
	rr2 := backend.request(t, http.MethodPost, pathGetPayload, getPayloadReq1)
	require.Equal(t, http.StatusOK, rr2.Code)

	payloadResp := new(arcadia.GetPayloadResponse)
	err = json.NewDecoder(rr2.Body).Decode(payloadResp)
	require.NoError(t, err)
	require.Equal(t, []hexutil.Bytes(nil), payloadResp.Transactions)
}

func managerSign(t *testing.T, sk *bls.SecretKey, payload any) *bls.Signature {
	payloadBytes, err := json.Marshal(payload)
	require.NoError(t, err)
	return bls.Sign(sk, payloadBytes)
}

func rollupSign(t *testing.T, sk *bls.SecretKey, payload any) *bls.Signature {
	payloadBytes, err := json.Marshal(payload)
	require.NoError(t, err)
	payloadHash, err := common.Sha256HashPayload(payloadBytes)
	require.NoError(t, err)
	return bls.Sign(sk, payloadHash)
}
