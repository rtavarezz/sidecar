package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/AnomalyFi/anchor/server/mocks"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/flashbots/go-boost-utils/bls"
	"github.com/stretchr/testify/require"
)

type testBackend struct {
	boost     *BoostService
	managerSk *bls.SecretKey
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
	return &backend
}

func (be *testBackend) request(t *testing.T, method, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	var err error

	if payload == nil {
		req, err = http.NewRequest(method, path, bytes.NewReader(nil))
	} else {
		payloadBytes, err2 := json.Marshal(payload)
		require.NoError(t, err2)
		req, err = http.NewRequest(method, path, bytes.NewReader(payloadBytes))
	}

	require.NoError(t, err)
	rr := httptest.NewRecorder()
	be.boost.getRouter().ServeHTTP(rr, req)
	return rr
}

func TestRegisterRollup(t *testing.T) {

}

// func TestWebserver(t *testing.T) {
// 	t.Run("errors when webserver is already existing", func(t *testing.T) {
// 		backend := newTestBackend(t, 1, time.Second)
// 		backend.boost.srv = &http.Server{}
// 		err := backend.boost.StartHTTPServer()
// 		require.Error(t, err)
// 	})

// 	t.Run("webserver error on invalid listenAddr", func(t *testing.T) {
// 		backend := newTestBackend(t, 1, time.Second)
// 		backend.boost.listenAddr = "localhost:876543"
// 		err := backend.boost.StartHTTPServer()
// 		require.Error(t, err)
// 	})
// }

// func TestWebserverRootHandler(t *testing.T) {
// 	backend := newTestBackend(t, 1, time.Second)

// 	// Check root handler
// 	req, _ := http.NewRequest(http.MethodGet, "/", nil)
// 	rr := httptest.NewRecorder()
// 	backend.boost.getRouter().ServeHTTP(rr, req)
// 	require.Equal(t, http.StatusOK, rr.Code)
// 	require.Equal(t, "{}\n", rr.Body.String())
// }

// func TestWebserverMaxHeaderSize(t *testing.T) {
// 	backend := newTestBackend(t, 1, time.Second)
// 	addr := "localhost:1234"
// 	backend.boost.listenAddr = addr
// 	go func() {
// 		err := backend.boost.StartHTTPServer()
// 		require.NoError(t, err)
// 	}()
// 	time.Sleep(time.Millisecond * 100)
// 	path := "http://" + addr + "?" + strings.Repeat("abc", 4000) // path with characters of size over 4kb
// 	code, err := SendHTTPRequest(context.Background(), *http.DefaultClient, http.MethodGet, path, "test", nil, nil, nil)
// 	require.Error(t, err)
// 	require.Equal(t, http.StatusRequestHeaderFieldsTooLarge, code)
// 	backend.boost.srv.Close()
// }

// func TestRegisterValidator(t *testing.T) {
// 	path := "/eth/v1/builder/validators"
// 	reg := builderApiV1.SignedValidatorRegistration{
// 		Message: &builderApiV1.ValidatorRegistration{
// 			FeeRecipient: _HexToAddress("0xdb65fEd33dc262Fe09D9a2Ba8F80b329BA25f941"),
// 			Timestamp:    time.Unix(1234356, 0),
// 			Pubkey: _HexToPubkey(
// 				"0x8a1d7b8dd64e0aafe7ea7b6c95065c9364cf99d38470c12ee807d55f7de1529ad29ce2c422e0b65e3d5a05c02caca249"),
// 		},
// 		Signature: _HexToSignature(
// 			"0x81510b571e22f89d1697545aac01c9ad0c1e7a3e778b3078bef524efae14990e58a6e960a152abd49de2e18d7fd3081c15d5c25867ccfad3d47beef6b39ac24b6b9fbf2cfa91c88f67aff750438a6841ec9e4a06a94ae41410c4f97b75ab284c"),
// 	}
// 	payload := []builderApiV1.SignedValidatorRegistration{reg}

// 	t.Run("Normal function", func(t *testing.T) {
// 		backend := newTestBackend(t, 1, time.Second)
// 		rr := backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, http.StatusOK, rr.Code)
// 		require.Equal(t, 1, backend.relays[0].GetRequestCount(path))
// 	})

// 	t.Run("Relay error response", func(t *testing.T) {
// 		backend := newTestBackend(t, 2, time.Second)

// 		backend.relays[0].ResponseDelay = 5 * time.Millisecond
// 		backend.relays[1].ResponseDelay = 5 * time.Millisecond

// 		rr := backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, http.StatusOK, rr.Code)
// 		require.Equal(t, 1, backend.relays[0].GetRequestCount(path))
// 		require.Equal(t, 1, backend.relays[1].GetRequestCount(path))

// 		// Now make one relay return an error
// 		backend.relays[0].overrideHandleRegisterValidator(func(w http.ResponseWriter, r *http.Request) {
// 			w.WriteHeader(http.StatusBadRequest)
// 		})
// 		rr = backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, http.StatusOK, rr.Code)
// 		require.Equal(t, 2, backend.relays[0].GetRequestCount(path))
// 		require.Equal(t, 2, backend.relays[1].GetRequestCount(path))

// 		// Now make both relays return an error - which should cause the request to fail
// 		backend.relays[1].overrideHandleRegisterValidator(func(w http.ResponseWriter, r *http.Request) {
// 			w.WriteHeader(http.StatusBadRequest)
// 		})
// 		rr = backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, `{"code":502,"message":"no successful relay response"}`+"\n", rr.Body.String())
// 		require.Equal(t, http.StatusBadGateway, rr.Code)
// 		require.Equal(t, 3, backend.relays[0].GetRequestCount(path))
// 		require.Equal(t, 3, backend.relays[1].GetRequestCount(path))
// 	})

// 	t.Run("mev-boost relay timeout works with slow relay", func(t *testing.T) {
// 		backend := newTestBackend(t, 1, 150*time.Millisecond) // 10ms max
// 		rr := backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, http.StatusOK, rr.Code)

// 		// Now make the relay return slowly, mev-boost should return an error
// 		backend.relays[0].ResponseDelay = 180 * time.Millisecond
// 		rr = backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, `{"code":502,"message":"no successful relay response"}`+"\n", rr.Body.String())
// 		require.Equal(t, http.StatusBadGateway, rr.Code)
// 		require.Equal(t, 2, backend.relays[0].GetRequestCount(path))
// 	})
// }

// func getHeaderPath(slot uint64, parentHash phase0.Hash32, pubkey phase0.BLSPubKey) string {
// 	return fmt.Sprintf("/eth/v1/builder/header/%d/%s/%s", slot, parentHash.String(), pubkey.String())
// }

// func TestGetPayload(t *testing.T) {
// 	path := "/eth/v1/builder/blinded_blocks"

// 	blockHash := _HexToHash("0x534809bd2b6832edff8d8ce4cb0e50068804fd1ef432c8362ad708a74fdc0e46")
// 	payload := &eth2ApiV1Capella.SignedBlindedBeaconBlock{
// 		Signature: _HexToSignature(
// 			"0x8c795f751f812eabbabdee85100a06730a9904a4b53eedaa7f546fe0e23cd75125e293c6b0d007aa68a9da4441929d16072668abb4323bb04ac81862907357e09271fe414147b3669509d91d8ffae2ec9c789a5fcd4519629b8f2c7de8d0cce9"),
// 		Message: &eth2ApiV1Capella.BlindedBeaconBlock{
// 			Slot:          1,
// 			ProposerIndex: 1,
// 			ParentRoot:    phase0.Root{0x01},
// 			StateRoot:     phase0.Root{0x02},
// 			Body: &eth2ApiV1Capella.BlindedBeaconBlockBody{
// 				RANDAOReveal: phase0.BLSSignature{0xa1},
// 				ETH1Data: &phase0.ETH1Data{
// 					BlockHash: blockHash[:],
// 				},
// 				Graffiti: phase0.Hash32{0xa2},
// 				SyncAggregate: &altair.SyncAggregate{
// 					SyncCommitteeBits: bitfield.NewBitvector512(),
// 				},
// 				ProposerSlashings: []*phase0.ProposerSlashing{},
// 				AttesterSlashings: []*phase0.AttesterSlashing{},
// 				Attestations:      []*phase0.Attestation{},
// 				Deposits:          []*phase0.Deposit{},
// 				VoluntaryExits:    []*phase0.SignedVoluntaryExit{},
// 				ExecutionPayloadHeader: &capella.ExecutionPayloadHeader{
// 					ParentHash:   _HexToHash("0xe28385e7bd68df656cd0042b74b69c3104b5356ed1f20eb69f1f925df47a3ab7"),
// 					BlockHash:    blockHash,
// 					BlockNumber:  12345,
// 					FeeRecipient: _HexToAddress("0xdb65fEd33dc262Fe09D9a2Ba8F80b329BA25f941"),
// 				},
// 			},
// 		},
// 	}

// 	t.Run("Okay response from relay", func(t *testing.T) {
// 		backend := newTestBackend(t, 1, time.Second)
// 		rr := backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
// 		require.Equal(t, 1, backend.relays[0].GetRequestCount(path))

// 		resp := new(builderApi.VersionedSubmitBlindedBlockResponse)
// 		err := json.Unmarshal(rr.Body.Bytes(), resp)
// 		require.NoError(t, err)
// 		require.Equal(t, payload.Message.Body.ExecutionPayloadHeader.BlockHash, resp.Capella.BlockHash)
// 	})

// 	t.Run("Bad response from relays", func(t *testing.T) {
// 		backend := newTestBackend(t, 2, time.Second)
// 		resp := &builderApi.VersionedSubmitBlindedBlockResponse{
// 			Version: spec.DataVersionCapella,
// 			Capella: &capella.ExecutionPayload{Withdrawals: []*capella.Withdrawal{}},
// 		}

// 		// 1/2 failing responses are okay
// 		backend.relays[0].GetPayloadResponse = resp
// 		rr := backend.request(t, http.MethodPost, path, payload)
// 		require.GreaterOrEqual(t, backend.relays[1].GetRequestCount(path)+backend.relays[0].GetRequestCount(path), 1)
// 		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

// 		// 2/2 failing responses are okay
// 		backend = newTestBackend(t, 2, time.Second)
// 		backend.relays[0].GetPayloadResponse = resp
// 		backend.relays[1].GetPayloadResponse = resp
// 		rr = backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, 1, backend.relays[0].GetRequestCount(path))
// 		require.Equal(t, 1, backend.relays[1].GetRequestCount(path))
// 		require.Equal(t, `{"code":502,"message":"no successful relay response"}`+"\n", rr.Body.String())
// 		require.Equal(t, http.StatusBadGateway, rr.Code, rr.Body.String())
// 	})

// 	t.Run("Retries on error from relay", func(t *testing.T) {
// 		backend := newTestBackend(t, 1, 2*time.Second)

// 		count := 0
// 		backend.relays[0].handlerOverrideGetPayload = func(w http.ResponseWriter, r *http.Request) {
// 			if count > 0 {
// 				// success response on the second attempt
// 				backend.relays[0].defaultHandleGetPayload(w)
// 			} else {
// 				w.WriteHeader(http.StatusInternalServerError)
// 				_, err := w.Write([]byte(`{"code":500,"message":"internal server error"}`))
// 				require.NoError(t, err)
// 			}
// 			count++
// 		}
// 		rr := backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
// 	})

// 	t.Run("Error after max retries are reached", func(t *testing.T) {
// 		backend := newTestBackend(t, 1, 0)

// 		count := 0
// 		maxRetries := 5

// 		backend.relays[0].handlerOverrideGetPayload = func(w http.ResponseWriter, r *http.Request) {
// 			count++
// 			if count > maxRetries {
// 				// success response after max retry attempts
// 				backend.relays[0].defaultHandleGetPayload(w)
// 			} else {
// 				w.WriteHeader(http.StatusInternalServerError)
// 				_, err := w.Write([]byte(`{"code":500,"message":"internal server error"}`))
// 				require.NoError(t, err)
// 			}
// 		}
// 		rr := backend.request(t, http.MethodPost, path, payload)
// 		require.Equal(t, 5, backend.relays[0].GetRequestCount(path))
// 		require.Equal(t, `{"code":502,"message":"no successful relay response"}`+"\n", rr.Body.String())
// 		require.Equal(t, http.StatusBadGateway, rr.Code, rr.Body.String())
// 	})
// }
