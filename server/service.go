package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/AnomalyFi/anchor/arcadia"
	"github.com/AnomalyFi/anchor/common"
	"github.com/AnomalyFi/anchor/config"
	"github.com/flashbots/go-boost-utils/bls"
	"github.com/flashbots/go-utils/httplogger"
	"github.com/gorilla/mux"
	"github.com/sirupsen/logrus"
)

var (
	errServerAlreadyRunning = errors.New("server already running")
	nilResponse             = struct{}{}
)

const ManagerSigHeader = "X-Sidecar-Manager-Sig"

type httpErrorResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// BoostServiceOpts provides all available options for use with NewBoostService
type BoostServiceOpts struct {
	Log        *logrus.Entry
	ListenAddr string

	ArcadiaURL    string
	ChainID       string
	ManagerPubkey *bls.PublicKey // for rollup registration & exits

	Mocking   bool
	SeqClient ISeqClient
}

// BoostService - the mev-boost service
type BoostService struct {
	listenAddr string
	srv        *http.Server

	log           *logrus.Entry
	arcadiaClient arcadia.IArcadiaClient
	chainID       string
	managerPubkey *bls.PublicKey

	// TODO: the reboot situation is not implemented, should add later when we finishing up with e2e tests
	registrationEpoch uint64
	optOutEpoch       uint64
	registrationL     sync.RWMutex

	seq ISeqClient
}

// NewBoostService created a new BoostService
func NewBoostService(opts BoostServiceOpts) (*BoostService, error) {
	_, err := url.Parse(opts.ArcadiaURL)
	if err != nil {
		return nil, err
	}
	arcadiaClient, err := arcadia.NewArcadiaClient(opts.Log, opts.ArcadiaURL)
	if err != nil {
		return nil, err
	}

	return &BoostService{
		log:           opts.Log,
		listenAddr:    opts.ListenAddr,
		chainID:       opts.ChainID,
		managerPubkey: opts.ManagerPubkey,

		seq:           opts.SeqClient,
		arcadiaClient: arcadiaClient,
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

	sig := req.Header.Get(ManagerSigHeader)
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

	// manager can submit a random request only for signature verification
	registration := new(common.RollupRegistration)
	if err := json.Unmarshal(payload, registration); err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	txID, epoch, err := m.seq.RegisterRollup(context.TODO(), registration)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	m.registrationL.Lock()
	m.optOutEpoch = 0
	m.registrationEpoch = epoch
	m.registrationL.Unlock()

	log.WithFields(logrus.Fields{
		"txID":         txID,
		"epoch":        epoch,
		"registration": registration,
	}).Info("rollup registered")

	m.respondOK(w, common.RollupRegistrationResponse{
		TxID:  txID,
		Epoch: epoch,
	})
}

// handleGetHeader requests bids from the relays
func (m *BoostService) handleRollupOptOut(w http.ResponseWriter, req *http.Request) {
	log := m.log.WithField("method", "registerValidator")
	log.Debug("registerValidator")

	sig := req.Header.Get(ManagerSigHeader)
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

	// manager can submit a random request only for signature verification
	registration := new(common.RollupRegistration)
	if err := json.Unmarshal(payload, registration); err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	txID, epoch, err := m.seq.OptOutRollup(context.TODO(), registration)
	if err != nil {
		m.respondError(w, http.StatusBadGateway, err.Error())
		log.WithError(err).Warn("unable to register rollup on SEQ")
		return
	}

	m.registrationL.Lock()
	m.registrationEpoch = 0
	m.optOutEpoch = epoch
	m.registrationL.Unlock()

	m.respondOK(w, common.RollupOptOutResponse{
		TxID:  txID,
		Epoch: epoch,
	})
}

func (m *BoostService) handleGetPayload(w http.ResponseWriter, req *http.Request) {
	log := m.log.WithField("method", "getPayload")
	log.Debug("getPayload request starts")

	m.registrationL.RLock()
	registered := m.registrationEpoch != 0
	optOutEpoch := m.optOutEpoch
	regEpoch := m.registrationEpoch
	m.registrationL.RUnlock()

	currentEpoch := m.seq.CurrentEpoch()
	// check timing
	if !registered || currentEpoch < regEpoch || (optOutEpoch != 0 && currentEpoch > optOutEpoch) {
		errMsg := fmt.Sprintf("rollup not registered(%t) or too early or exited, currentEpoch(%d), optOutEpoch(%d), regsiteredAt(%d)", registered, currentEpoch, optOutEpoch, regEpoch)
		m.log.Debug(errMsg)
		m.respondError(w, http.StatusTooEarly, errMsg)
		return
	}

	// check signature
	sig := req.Header.Get(common.RollupSigHeader)
	payload, err := io.ReadAll(req.Body)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	payloadHash, err := common.Sha256HashPayload(payload)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	log = m.log.WithFields(logrus.Fields{
		"payload": payload,
		"sig":     sig,
	})
	log.Debug("payload req received")

	sigBytes, err := hexutil.Decode(sig)
	if err != nil {
		m.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	pkBytes := m.managerPubkey.Bytes()
	verified, err := bls.VerifySignatureBytes(payloadHash, sigBytes, pkBytes[:])
	if err != nil || !verified {
		log.WithFields(logrus.Fields{
			"err":      err,
			"verified": verified,
		}).Warn("unable to verify signature")
		m.respondError(w, http.StatusBadRequest, ErrUnauthenticated.Error())
		return
	}

	getPayloadReq := new(arcadia.GetPayloadRequest)
	if err := json.Unmarshal(payload, getPayloadReq); err != nil {
		m.respondError(w, http.StatusBadRequest, ErrUnableToMarshalPayload.Error())
		return
	}

	getPayloadResp, err := m.arcadiaClient.GetPayload(getPayloadReq, sig)
	if err != nil {
		m.log.WithError(err).Warn("unable to get payload")
		m.respondError(w, http.StatusBadRequest, ErrUnableToGetPayload.Error())
		return
	}

	m.respondOK(w, getPayloadResp)
}
