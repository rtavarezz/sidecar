package server

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/AnomalyFi/hypersdk/codec"
	"github.com/AnomalyFi/nodekit-seq/auth"
	"github.com/AnomalyFi/nodekit-seq/types"
	"github.com/AnomalyFi/sidecar/arcadia"
	marcadia "github.com/AnomalyFi/sidecar/arcadia/mocks"
	"github.com/AnomalyFi/sidecar/common"
	"github.com/AnomalyFi/sidecar/da"
	mda "github.com/AnomalyFi/sidecar/da/mocks"
	mseq "github.com/AnomalyFi/sidecar/server/mocks"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/flashbots/go-boost-utils/bls"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const testChainID = "0x96"

type testBackend struct {
	boost          *SidecarService
	managerSk      *bls.SecretKey
	mockSeq        *mseq.MockISeqClient
	mockArcadiaCli *marcadia.MockIArcadiaClient
	mockDACli      *mda.MockIDAClient
}

// newTestBackend creates a new backend, initializes mock relays, registers them and return the instance
func newTestBackend(t *testing.T) *testBackend {
	t.Helper()

	sk, pk, err := bls.GenerateNewKeypair()
	require.NoError(t, err)
	backend := testBackend{
		managerSk: sk,
	}

	testLog.Logger.SetLevel(logrus.DebugLevel)

	mockSeqCli := mseq.NewMockISeqClient(t)
	mockArcadiaCli := marcadia.NewMockIArcadiaClient(t)
	mockDACli := mda.NewMockIDAClient(t)

	mockSeqCli.EXPECT().RollupRegistrationInfo(mock.Anything).Return(nil, nil).Once()
	mockArcadiaCli.EXPECT().Ping().Return(nil).Once()

	opts := SidecarServiceOpts{
		Log:           testLog,
		ListenAddr:    "localhost:12345",
		ChainID:       "0xb090",
		ManagerPubkey: pk,

		Mocking:       true,
		SeqClient:     mockSeqCli,
		DAClient:      mockDACli,
		ArcadiaClient: mockArcadiaCli,
	}

	service, err := NewSidecarService(opts)
	require.NoError(t, err)

	backend.boost = service
	backend.mockSeq = mockSeqCli
	backend.mockArcadiaCli = mockArcadiaCli
	backend.mockDACli = mockDACli
	return &backend
}

func (be *testBackend) request(t *testing.T, method, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	var err error

	var sigStr string
	switch path {
	case pathGetPayload:
		fallthrough
	case pathGetPayloadDA:
		fallthrough
	case pathOptOutRollup:
		fallthrough
	case pathRegisterRollup:
		sig := managerSign(t, be.managerSk, payload)
		sigBytes := sig.Bytes()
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
	req.Header.Set(ManagerSigHeader, sigStr)
	rr := httptest.NewRecorder()
	be.boost.getRouter().ServeHTTP(rr, req)
	return rr
}

func TestRegisterRollup(t *testing.T) {
	testID := ids.GenerateTestID()
	testFeeRecipient := codec.CreateAddress(auth.BLSID, testID)

	t.Run("test response is correct when can register", func(t *testing.T) {
		_, seqPubkey, err := bls.GenerateNewKeypair()
		require.NoError(t, err)
		seqPubkeyBytes := seqPubkey.Bytes()

		chainID, err := hexutil.DecodeBig(testChainID)
		require.NoError(t, err)
		namespace := make([]byte, 8)
		binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

		regReq := common.RollupRegistration{
			FeeReceipient:   testFeeRecipient,
			SequencerPubkey: seqPubkeyBytes[:],
			Namespace:       namespace,
		}

		testTxID := ids.GenerateTestID()
		backend := newTestBackend(t)
		backend.mockSeq.EXPECT().RegisterRollup(mock.Anything, &regReq).Return(testTxID, uint64(10), nil)

		rr := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
		require.Equal(t, http.StatusOK, rr.Code)

		regResp := new(common.RollupRegistrationResponse)
		err = json.NewDecoder(rr.Body).Decode(regResp)
		require.NoError(t, err)
		require.Equal(t, uint64(10), regResp.Epoch)
		require.Equal(t, testTxID, regResp.TxID)
	})

	t.Run("test response is correct when cannot register", func(t *testing.T) {
		_, seqPubkey, err := bls.GenerateNewKeypair()
		require.NoError(t, err)
		seqPubkeyBytes := seqPubkey.Bytes()

		chainID, err := hexutil.DecodeBig(testChainID)
		require.NoError(t, err)
		namespace := make([]byte, 8)
		binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

		regReq := common.RollupRegistration{
			FeeReceipient:   testFeeRecipient,
			SequencerPubkey: seqPubkeyBytes[:],
			Namespace:       namespace,
		}

		testTxID := ids.GenerateTestID()
		backend := newTestBackend(t)
		backend.mockSeq.EXPECT().RegisterRollup(mock.Anything, &regReq).Return(testTxID, uint64(0), ErrRegistrationTxNotIncluded)

		rr := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
		require.Equal(t, http.StatusBadRequest, rr.Code)
	})
}

func TestOptoutRollup(t *testing.T) {
	testID := ids.GenerateTestID()
	testFeeRecipient := codec.CreateAddress(auth.BLSID, testID)

	_, seqPubkey, err := bls.GenerateNewKeypair()
	require.NoError(t, err)
	seqPubkeyBytes := seqPubkey.Bytes()

	chainID, err := hexutil.DecodeBig(testChainID)
	require.NoError(t, err)
	namespace := make([]byte, 8)
	binary.LittleEndian.PutUint64(namespace, chainID.Uint64())

	regReq := common.RollupRegistration{
		FeeReceipient:   testFeeRecipient,
		SequencerPubkey: seqPubkeyBytes[:],
		Namespace:       namespace,
	}

	testTxID := ids.GenerateTestID()
	backend := newTestBackend(t)
	backend.mockSeq.EXPECT().OptOutRollup(mock.Anything, &regReq).Return(testTxID, uint64(10), nil)

	rr := backend.request(t, http.MethodPost, pathOptOutRollup, regReq)
	require.Equal(t, http.StatusOK, rr.Code)

	regResp := new(common.RollupOptOutResponse)
	err = json.NewDecoder(rr.Body).Decode(regResp)
	require.NoError(t, err)
	require.Equal(t, uint64(10), regResp.Epoch)
	require.Equal(t, testTxID, regResp.TxID)
}

func TestGetPayload(t *testing.T) {
	t.Run("normal case", func(t *testing.T) {
		testID := ids.GenerateTestID()
		testFeeRecipient := codec.CreateAddress(auth.BLSID, testID)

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
		regReq := common.RollupRegistration{
			FeeReceipient:   testFeeRecipient,
			SequencerPubkey: seqPubkeyBytes[:],
			Namespace:       namespace,
		}

		testTxID := ids.GenerateTestID()
		backend.mockSeq.EXPECT().RegisterRollup(mock.Anything, &regReq).Return(testTxID, uint64(10), nil)

		rr1 := backend.request(t, http.MethodPost, pathRegisterRollup, regReq)
		require.Equal(t, http.StatusOK, rr1.Code)

		regResp := new(common.RollupRegistrationResponse)
		err = json.NewDecoder(rr1.Body).Decode(regResp)
		require.NoError(t, err)
		require.Equal(t, uint64(10), regResp.Epoch)
		require.Equal(t, testTxID, regResp.TxID)

		// 3. registered then get payload
		getPayloadReq1 := arcadia.GetPayloadRequest{
			ChainID:     testChainID,
			BlockNumber: 100,
		}
		backend.mockSeq.EXPECT().CurrentEpoch().Once().Return(uint64(10))
		backend.mockArcadiaCli.EXPECT().GetPayload(&getPayloadReq1, mock.Anything).Return(&arcadia.GetPayloadResponse{
			Transactions: nil,
		}, nil)
		rr2 := backend.request(t, http.MethodPost, pathGetPayload, getPayloadReq1)
		require.Equal(t, http.StatusOK, rr2.Code)

		payloadResp := new(arcadia.GetPayloadResponse)
		err = json.NewDecoder(rr2.Body).Decode(payloadResp)
		require.NoError(t, err)
		require.Equal(t, []hexutil.Bytes(nil), payloadResp.Transactions)
	})

	t.Run("test when arcadia is down, payload is on DA and the height is lastSeenHeight+1", func(t *testing.T) {
		backend := newTestBackend(t)
		backend.boost.registrationEpoch = uint64(1)
		backend.boost.optOutEpoch = uint64(20)
		backend.boost.registrationHeight = uint64(90)
		backend.boost.latestHeight = uint64(110)
		backend.boost.arcadiaDown.Store(true)

		rollupChainID := big.NewInt(45200)
		rollupChainIDStr := hexutil.EncodeBig(rollupChainID)
		rollupHeight := uint64(111)

		mockRollupCerts := &common.RollupBlockCertInfo{
			RoBCert: &types.DACertInfo{},
		}
		mockEthTxs := []hexutil.Bytes{
			[]byte("test-tx1"),
		}
		backend.mockArcadiaCli.EXPECT().Ping().Return(errors.New("arcadia is down"))
		backend.mockSeq.EXPECT().GetRollupBlockCerts(mock.Anything, rollupChainIDStr, rollupHeight, true).Return(mockRollupCerts, nil)
		// when arcadia is down, we don't need to check epoch info but only the rollup height
		backend.mockSeq.EXPECT().CurrentEpoch().Return(uint64(22))
		backend.mockDACli.EXPECT().GetPayloadByCerts(mock.Anything, mockRollupCerts).Return(mockEthTxs, nil)

		getPayloadReq := common.GetPayloadRequest{
			ChainID:     rollupChainIDStr,
			BlockNumber: rollupHeight,
		}
		rr := backend.request(t, http.MethodPost, pathGetPayload, getPayloadReq)
		rrBody, err := io.ReadAll(rr.Body)
		require.NoError(t, err)
		t.Logf("rrBody: %s\n", rrBody)
		require.Equal(t, http.StatusOK, rr.Code)
		getPayloadResp := new(common.GetPayloadResponse)
		err = json.Unmarshal(rrBody, getPayloadResp)
		require.NoError(t, err)
		require.Equal(t, mockEthTxs, getPayloadResp.Transactions)
	})

	t.Run("test when arcadia is down, payload is not on DA and the height is lastSeenHeight+1", func(t *testing.T) {
		backend := newTestBackend(t)
		backend.boost.registrationEpoch = uint64(1)
		backend.boost.optOutEpoch = uint64(20)
		backend.boost.registrationHeight = uint64(90)
		backend.boost.latestHeight = uint64(110)
		backend.boost.arcadiaDown.Store(true)

		rollupChainID := big.NewInt(45200)
		rollupChainIDStr := hexutil.EncodeBig(rollupChainID)
		rollupHeight := uint64(111)

		backend.mockArcadiaCli.EXPECT().Ping().Return(errors.New("arcadia is down"))
		backend.mockSeq.EXPECT().GetRollupBlockCerts(mock.Anything, rollupChainIDStr, rollupHeight, true).Return(nil, nil)
		// when arcadia is down, we don't need to check epoch info but only the rollup height
		backend.mockSeq.EXPECT().CurrentEpoch().Return(uint64(22))

		getPayloadReq := common.GetPayloadRequest{
			ChainID:     rollupChainIDStr,
			BlockNumber: rollupHeight,
		}
		rr := backend.request(t, http.MethodPost, pathGetPayload, getPayloadReq)
		rrBody, err := io.ReadAll(rr.Body)
		require.NoError(t, err)
		t.Logf("rrBody: %s\n", rrBody)
		require.Equal(t, http.StatusTooEarly, rr.Code)
	})
}

func TestGetPayloadFromDA(t *testing.T) {
	t.Run("test height within the managed range", func(t *testing.T) {
		backend := newTestBackend(t)
		backend.boost.registrationHeight = uint64(90)
		backend.boost.latestHeight = uint64(110)

		rollupChainID := big.NewInt(45200)
		rollupChainIDStr := hexutil.EncodeBig(rollupChainID)
		rollupHeight := uint64(102)

		prevRoBTobNonce := uint64(1)
		curRoBToBNonce := uint64(4)

		newBlobInfo := func(blobID []byte) []byte {
			blob := &da.BlobInfo{
				BlobID: []da.DACertificate{da.DACertificate(blobID)},
			}
			raw, err := json.Marshal(blob)
			require.NoError(t, err)
			return raw
		}

		certInfo := common.RollupBlockCertInfo{
			RoBCert: &types.DACertInfo{
				DAType:      da.CelestiaDA,
				ChainID:     rollupChainIDStr,
				BlockNumber: rollupHeight,
				ToBNonce:    curRoBToBNonce,
				Cert:        newBlobInfo([]byte("rob-blob-id")),
			},
			ToBCerts: func() []*types.DACertInfo {
				certs := make([]*types.DACertInfo, 0)
				for nonce := prevRoBTobNonce; nonce <= curRoBToBNonce; nonce++ {
					cert := types.DACertInfo{
						DAType:      da.CelestiaDA,
						ChainID:     "tob",
						BlockNumber: nonce,
						ToBNonce:    nonce,
						Cert:        newBlobInfo([]byte(fmt.Sprintf("tob-blob-id-%d", nonce))),
					}
					certs = append(certs, &cert)
				}
				return certs
			}(),
		}
		mockPayloadTxs := []hexutil.Bytes{
			[]byte("tx1"),
			[]byte("tx2"),
			[]byte("tx3"),
		}
		backend.mockSeq.EXPECT().GetRollupBlockCerts(mock.Anything, rollupChainIDStr, rollupHeight, false).Return(&certInfo, nil)
		backend.mockDACli.EXPECT().GetPayloadByCerts(mock.Anything, &certInfo).Return(mockPayloadTxs, nil)
		backend.mockArcadiaCli.EXPECT().Ping().Return(nil)

		getPayloadReq := arcadia.GetPayloadRequest{
			ChainID:     rollupChainIDStr,
			BlockNumber: rollupHeight,
		}
		rr := backend.request(t, http.MethodPost, pathGetPayloadDA, getPayloadReq)
		rrBody, err := io.ReadAll(rr.Body)
		require.NoError(t, err)
		t.Logf("rrBody: %s\n", rrBody)
		require.Equal(t, http.StatusOK, rr.Code)

		payloadResp := new(arcadia.GetPayloadResponse)
		err = json.Unmarshal(rrBody, payloadResp)
		require.NoError(t, err)
		require.Equal(t, mockPayloadTxs, payloadResp.Transactions)
	})

	t.Run("test with arcadia is down", func(t *testing.T) {
		backend := newTestBackend(t)
		backend.boost.registrationHeight = uint64(90)
		backend.boost.latestHeight = uint64(110)

		rollupChainID := big.NewInt(45200)
		rollupChainIDStr := hexutil.EncodeBig(rollupChainID)
		rollupHeight := uint64(102)

		backend.mockArcadiaCli.EXPECT().Ping().Return(errors.New("arcadia is down"))
		backend.mockSeq.EXPECT().OptOutRollup(mock.Anything, mock.Anything).Return(ids.Empty, uint64(100), nil).Maybe()

		getPayloadReq := arcadia.GetPayloadRequest{
			ChainID:     rollupChainIDStr,
			BlockNumber: rollupHeight,
		}
		rr := backend.request(t, http.MethodPost, pathGetPayloadDA, getPayloadReq)
		rrBody, err := io.ReadAll(rr.Body)
		require.NoError(t, err)
		t.Logf("rrBody: %s\n", rrBody)
		require.Equal(t, http.StatusTooEarly, rr.Code)
	})

}

func managerSign(t *testing.T, sk *bls.SecretKey, payload any) *bls.Signature {
	t.Helper()
	payloadBytes, err := json.Marshal(payload)
	require.NoError(t, err)
	payloadHash, err := common.Sha256HashPayload(payloadBytes)
	require.NoError(t, err)
	return bls.Sign(sk, payloadHash)
}
