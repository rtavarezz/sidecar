package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/ava-labs/avalanchego/ids"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/AnomalyFi/hypersdk/chain"
	"github.com/AnomalyFi/hypersdk/crypto/ed25519"

	"github.com/AnomalyFi/anchor/common"
	"github.com/AnomalyFi/anchor/config"
	builderSpec "github.com/attestantio/go-builder-client/spec"
	eth2ApiV1Bellatrix "github.com/attestantio/go-eth2-client/api/v1/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/flashbots/go-boost-utils/bls"
	"github.com/flashbots/go-utils/httplogger"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/sirupsen/logrus"
)

var (
	errNoRelays                  = errors.New("no relays")
	errInvalidSlot               = errors.New("invalid slot")
	errInvalidHash               = errors.New("invalid hash")
	errInvalidPubkey             = errors.New("invalid pubkey")
	errNoSuccessfulRelayResponse = errors.New("no successful relay response")
	errServerAlreadyRunning      = errors.New("server already running")
)

const MANAGER_SIG = "X-SIDECAR-MANAGER-SIG"

var (
	nilHash     = phase0.Hash32{}
	nilResponse = struct{}{}
)

type httpErrorResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// AuctionTranscript is the bid and blinded block received from the relay send to the relay monitor
type AuctionTranscript struct {
	Bid        *builderSpec.VersionedSignedBuilderBid       // TODO: proper json marshalling and unmarshalling
	Acceptance *eth2ApiV1Bellatrix.SignedBlindedBeaconBlock `json:"acceptance"`
}

type slotUID struct {
	slot uint64
	uid  uuid.UUID
}

// BoostServiceOpts provides all available options for use with NewBoostService
type BoostServiceOpts struct {
	Log        *logrus.Entry
	ListenAddr string

	ManagerPubkey string // for rollup registration & exits
	ChainID       string
	ArcadiaUrl    string

	Mocking bool
}

// BoostService - the mev-boost service
type BoostService struct {
	listenAddr string
	srv        *http.Server

	log           *logrus.Entry
	arcadiaUrl    string
	arcadiaProxy  *httputil.ReverseProxy
	chainID       string
	managerPubkey *bls.PublicKey

	registrationInfo *common.RollupRegistration
	registrationL    sync.RWMutex
	optOutEpoch      uint64

	// TODO: to be removed?
	optOutCheck  *bool
	optOutCheckL sync.Mutex

	mocking bool

	seq ISeqClient
}

// NewBoostService created a new BoostService
func NewBoostService(opts BoostServiceOpts) (*BoostService, error) {
	seqSiginingKeyBytes, err := hex.DecodeString(config.SeqSigningKey)
	if err != nil {
		return nil, err
	}
	seqSigningKey := ed25519.PrivateKey(seqSiginingKeyBytes)
	seqChainID, err := ids.FromString(config.SeqChainID)
	if err != nil {
		return nil, err
	}

	var seqClient ISeqClient = nil
	if !opts.Mocking {
		seqCli, err := NewSeqClient(seqSigningKey, config.SeqURI, uint32(config.SeqNetworkID), seqChainID)
		if err != nil {
			return nil, err
		}

		seqClient = seqCli
	}

	optOut := false

	arcadiaURL, err := url.Parse(opts.ArcadiaUrl)
	if err != nil {
		return nil, err
	}

	managerPkBytes, err := hexutil.Decode(opts.ManagerPubkey)
	if err != nil {
		return nil, err
	}
	managerPk, err := bls.PublicKeyFromBytes(managerPkBytes)
	if err != nil {
		return nil, err
	}

	return &BoostService{
		listenAddr: opts.ListenAddr,
		log:        opts.Log,

		arcadiaUrl:    opts.ArcadiaUrl,
		arcadiaProxy:  httputil.NewSingleHostReverseProxy(arcadiaURL),
		optOutCheck:   &optOut,
		chainID:       opts.ChainID,
		managerPubkey: managerPk,

		mocking: opts.Mocking,
		seq:     seqClient,
	}, nil
}

func (m *BoostService) respondError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	resp := httpErrorResp{code, message}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		m.log.WithField("response", resp).WithError(err).Error("Couldn't write error response")
		http.Error(w, "", http.StatusInternalServerError)
	}
}

func (m *BoostService) respondOK(w http.ResponseWriter, response any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		m.log.WithField("response", response).WithError(err).Error("Couldn't write OK response")
		http.Error(w, "", http.StatusInternalServerError)
	}
}

func (m *BoostService) getRouter() http.Handler {
	r := mux.NewRouter()
	r.HandleFunc("/", m.handleRoot)

	r.HandleFunc(pathRegisterRollup, m.handleRollupRegister).Methods(http.MethodPost)
	r.HandleFunc(pathOptOutRollup, m.handleRollupOptOut).Methods(http.MethodPost)
	r.HandleFunc(pathGetPayload, m.handleGetPayload).Methods(http.MethodPost)

	r.Use(mux.CORSMethodMiddleware(r))
	loggedRouter := httplogger.LoggingMiddlewareLogrus(m.log, r)
	return loggedRouter
}

// StartHTTPServer starts the HTTP server for this boost service instance
func (m *BoostService) StartHTTPServer() error {
	if m.srv != nil {
		return errServerAlreadyRunning
	}

	m.srv = &http.Server{
		Addr:    m.listenAddr,
		Handler: m.getRouter(),

		ReadTimeout:       time.Duration(config.ServerReadTimeoutMs) * time.Millisecond,
		ReadHeaderTimeout: time.Duration(config.ServerReadHeaderTimeoutMs) * time.Millisecond,
		WriteTimeout:      time.Duration(config.ServerWriteTimeoutMs) * time.Millisecond,
		IdleTimeout:       time.Duration(config.ServerIdleTimeoutMs) * time.Millisecond,

		MaxHeaderBytes: config.ServerMaxHeaderBytes,
	}

	err := m.srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (m *BoostService) handleRoot(w http.ResponseWriter, _ *http.Request) {
	m.respondOK(w, nilResponse)
}

// TODO we want to be registering the rollup here. By default rollups stay opted into all epochs.
// handleRegisterValidator - returns 200 if at least one relay returns 200, else 502
func (m *BoostService) handleRollupRegister(w http.ResponseWriter, req *http.Request) {
	log := m.log.WithField("method", "registerValidator")
	log.Debug("registerValidator")

	sig := req.Header.Get(MANAGER_SIG)
	payload, err := io.ReadAll(req.Body)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	sigBytes, err := hexutil.Decode(sig)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	pkBytes := m.managerPubkey.Bytes()
	verified, err := bls.VerifySignatureBytes(payload, sigBytes, pkBytes[:])
	if err != nil || !verified {
		m.respondError(w, http.StatusBadRequest, fmt.Sprintf("either not verified: %t or err: %s", verified, err.Error()))
		return
	}

	registration := new(common.RollupRegistration)
	if err := json.Unmarshal(payload, registration); err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	ua := UserAgent(req.Header.Get("User-Agent"))
	log = log.WithFields(logrus.Fields{
		"ua": ua,
	})

	txID, err := m.seq.RegisterRollup(context.TODO(), registration)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		log.WithError(err).Warn("unable to register rollup on SEQ")
		return
	}

	m.registrationL.Lock()
	m.registrationInfo = registration
	m.registrationL.Unlock()

	m.respondOK(w, common.RollupRegistrationResponse{
		TxID: txID,
	})
}

// handleGetHeader requests bids from the relays
func (m *BoostService) handleRollupOptOut(w http.ResponseWriter, req *http.Request) {
	log := m.log.WithField("method", "registerValidator")
	log.Debug("registerValidator")

	m.registrationL.RLock()
	registrationInfo := m.registrationInfo
	m.registrationL.RUnlock()

	if registrationInfo == nil {
		m.respondError(w, http.StatusBadRequest, "rollup not registered yet")
		return
	}

	sig := req.Header.Get(MANAGER_SIG)
	payload, err := io.ReadAll(req.Body)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	sigBytes, err := hexutil.Decode(sig)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	pkBytes := m.managerPubkey.Bytes()
	verified, err := bls.VerifySignatureBytes(payload, sigBytes, pkBytes[:])
	if err != nil || !verified {
		m.respondError(w, http.StatusBadRequest, fmt.Sprintf("either not verified: %t or err: %s", verified, err.Error()))
		return
	}

	optout := new(common.RollupOptOut)
	if err := json.Unmarshal(payload, optout); err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	// TODO: this is optional cuz on SEQ, it should check if the namespace is matching with the regsitered rollup manager pubkey
	if !bytes.Equal(optout.Namespace, registrationInfo.Namespace) {
		m.respondError(w, http.StatusBadRequest, "not the correct namespace to opt out")
		return
	}

	ua := UserAgent(req.Header.Get("User-Agent"))
	log = log.WithFields(logrus.Fields{
		"ua": ua,
	})

	txID, exitEpoch, err := m.seq.OptOutRollup(context.TODO(), registrationInfo)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	m.registrationL.Lock()
	m.registrationInfo = nil
	m.optOutEpoch = exitEpoch
	m.registrationL.Unlock()

	m.respondOK(w, common.RollupOptOutResponse{
		TxID:  txID,
		Epoch: exitEpoch,
	})
}

func (m *BoostService) handleGetPayload(w http.ResponseWriter, req *http.Request) {
	log := m.log.WithField("method", "getPayload")
	log.Debug("getPayload request starts")

	m.registrationL.RLock()
	registered := m.registrationInfo != nil
	m.registrationL.RUnlock()

	currentEpoch := m.seq.CurrentEpoch()

	if !registered || (m.optOutEpoch != 0 && currentEpoch > m.optOutEpoch) {
		m.respondError(w, http.StatusTooEarly, "rollup not registered or exited")
		return
	}

	if m.mocking {
		m.respondOK(w, nil)
		return
	}

	arcadiaGetPayloadURL, err := url.Parse(pathArcadiaGetPayload)
	if err != nil {
		m.respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	req.URL = arcadiaGetPayloadURL
	// proxy to arcadia if rollup is registered
	m.arcadiaProxy.ServeHTTP(w, req)
}

type SubmitMsgTxArgs struct {
	ChainId          string `json:"chain_id"`
	NetworkID        uint32 `json:"network_id"`
	SecondaryChainId []byte `json:"secondary_chain_id"`
	Data             []byte `json:"data"`
}

type SEQResponse struct {
	Prnt   ids.ID `json:"parent"`
	Tmstmp int64  `json:"timestamp"`
	Hght   uint64 `json:"height"`

	Txs []*chain.Transaction `json:"txs"`
}
