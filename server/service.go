package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/AnomalyFi/sidecar/arcadia"
	"github.com/AnomalyFi/sidecar/common"
	"github.com/AnomalyFi/sidecar/config"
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

// SidecarServiceOpts provides all available options for use with NewSidecarService
type SidecarServiceOpts struct {
	Log        *logrus.Entry
	ListenAddr string

	ArcadiaURL    string
	ChainID       string
	ManagerPubkey *bls.PublicKey // for rollup registration & exits

	Mocking   bool
	SeqClient ISeqClient
}

// SidecarService - the sidecar service
type SidecarService struct {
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

// NewSidecarService created a new SidecarService
func NewSidecarService(opts SidecarServiceOpts) (*SidecarService, error) {
	_, err := url.Parse(opts.ArcadiaURL)
	if err != nil {
		return nil, err
	}
	arcadiaClient, err := arcadia.NewArcadiaClient(opts.Log, opts.ArcadiaURL)
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	registration, err := opts.SeqClient.RollupRegistrationInfo(ctx)
	if err != nil && !strings.Contains(err.Error(), "not such rollup") {
		return nil, err
	}

	startEpoch := uint64(0)
	optoutEpoch := uint64(0)
	if registration != nil {
		opts.Log.WithFields(logrus.Fields{
			"startEpoch":  registration.StartEpoch,
			"optoutEpoch": registration.ExitEpoch,
		}).Info("rollup registration info on chain")

		startEpoch = registration.StartEpoch
		optoutEpoch = registration.ExitEpoch
	}

	return &SidecarService{
		log:           opts.Log,
		listenAddr:    opts.ListenAddr,
		chainID:       opts.ChainID,
		managerPubkey: opts.ManagerPubkey,

		registrationEpoch: startEpoch,
		optOutEpoch:       optoutEpoch,

		seq:           opts.SeqClient,
		arcadiaClient: arcadiaClient,
	}, nil
}

func (s *SidecarService) respondError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	resp := httpErrorResp{code, message}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.log.WithField("response", resp).WithError(err).Error("Couldn't write error response")
		http.Error(w, "", http.StatusInternalServerError)
	}
}

func (s *SidecarService) respondOK(w http.ResponseWriter, response any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		s.log.WithField("response", response).WithError(err).Error("Couldn't write OK response")
		http.Error(w, "", http.StatusInternalServerError)
	}
}

func (s *SidecarService) getRouter() http.Handler {
	r := mux.NewRouter()

	r.HandleFunc(pathRegisterRollup, s.handleRollupRegister).Methods(http.MethodPost)
	r.HandleFunc(pathOptOutRollup, s.handleRollupOptOut).Methods(http.MethodPost)
	r.HandleFunc(pathGetPayload, s.handleGetPayload).Methods(http.MethodPost)
	r.HandleFunc(pathRollupStatus, s.handleGetRollupRegistered).Methods(http.MethodPost)

	r.Use(mux.CORSMethodMiddleware(r))
	loggedRouter := httplogger.LoggingMiddlewareLogrus(s.log, r)
	return loggedRouter
}

// StartHTTPServer starts the HTTP server for this boost service instance
func (s *SidecarService) StartHTTPServer() error {
	if s.srv != nil {
		return errServerAlreadyRunning
	}

	s.srv = &http.Server{
		Addr:    s.listenAddr,
		Handler: s.getRouter(),

		ReadTimeout:       time.Duration(config.ServerReadTimeoutMs) * time.Millisecond,
		ReadHeaderTimeout: time.Duration(config.ServerReadHeaderTimeoutMs) * time.Millisecond,
		WriteTimeout:      time.Duration(config.ServerWriteTimeoutMs) * time.Millisecond,
		IdleTimeout:       time.Duration(config.ServerIdleTimeoutMs) * time.Millisecond,

		MaxHeaderBytes: config.ServerMaxHeaderBytes,
	}

	err := s.srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *SidecarService) handleRollupRegister(w http.ResponseWriter, req *http.Request) {
	log := s.log.WithField("method", "handleRollupRegister")
	log.Debug("register rollup")

	sig := req.Header.Get(ManagerSigHeader)
	payload, err := io.ReadAll(req.Body)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	sigBytes, err := hexutil.Decode(sig)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	pkBytes := s.managerPubkey.Bytes()
	verified, err := bls.VerifySignatureBytes(payload, sigBytes, pkBytes[:])
	if err != nil || !verified {
		s.respondError(w, http.StatusBadRequest, fmt.Sprintf("either not verified: %t or err: %s", verified, err))
		return
	}

	// manager can submit a random request only for signature verification
	registration := new(common.RollupRegistration)
	if err := json.Unmarshal(payload, registration); err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	log.WithField("registration", registration).Debug("registration info")

	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	txID, epoch, err := s.seq.RegisterRollup(ctx, registration)
	if err != nil {
		s.log.WithError(err).Warn("unable to register rollup")
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.registrationL.Lock()
	s.optOutEpoch = 0
	s.registrationEpoch = epoch
	s.registrationL.Unlock()

	log.WithFields(logrus.Fields{
		"txID":         txID,
		"epoch":        epoch,
		"registration": registration,
	}).Info("rollup registered")

	s.respondOK(w, common.RollupRegistrationResponse{
		TxID:  txID,
		Epoch: epoch,
	})
}

// handleGetHeader requests bids from the relays
func (s *SidecarService) handleRollupOptOut(w http.ResponseWriter, req *http.Request) {
	log := s.log.WithField("method", "handleRollupOptOut")
	log.Debug("opt out rollup")

	sig := req.Header.Get(ManagerSigHeader)
	payload, err := io.ReadAll(req.Body)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	sigBytes, err := hexutil.Decode(sig)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	pkBytes := s.managerPubkey.Bytes()
	verified, err := bls.VerifySignatureBytes(payload, sigBytes, pkBytes[:])
	if err != nil || !verified {
		s.respondError(w, http.StatusBadRequest, fmt.Sprintf("either not verified: %t or err: %s", verified, err.Error()))
		return
	}

	// manager can submit a random request only for signature verification
	registration := new(common.RollupRegistration)
	if err := json.Unmarshal(payload, registration); err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	txID, epoch, err := s.seq.OptOutRollup(context.TODO(), registration)
	if err != nil {
		s.respondError(w, http.StatusBadGateway, err.Error())
		log.WithError(err).Warn("unable to register rollup on SEQ")
		return
	}

	s.registrationL.Lock()
	s.registrationEpoch = 0
	s.optOutEpoch = epoch
	s.registrationL.Unlock()

	s.respondOK(w, common.RollupOptOutResponse{
		TxID:  txID,
		Epoch: epoch,
	})
}

func (s *SidecarService) handleGetPayload(w http.ResponseWriter, req *http.Request) {
	log := s.log.WithField("method", "getPayload")
	log.Debug("getPayload request starts")

	s.registrationL.RLock()
	registered := s.registrationEpoch != 0
	optOutEpoch := s.optOutEpoch
	regEpoch := s.registrationEpoch
	s.registrationL.RUnlock()

	currentEpoch := s.seq.CurrentEpoch()
	// check timing
	if !registered || currentEpoch < regEpoch || (optOutEpoch != 0 && currentEpoch > optOutEpoch) {
		errMsg := fmt.Sprintf("rollup not registered(%t) or too early or exited, currentEpoch(%d), optOutEpoch(%d), regsiteredAt(%d)", registered, currentEpoch, optOutEpoch, regEpoch)
		s.log.Debug(errMsg)
		s.respondError(w, http.StatusTooEarly, errMsg)
		return
	}

	// check signature
	sig := req.Header.Get(common.RollupSigHeader)
	payload, err := io.ReadAll(req.Body)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	payloadHash, err := common.Sha256HashPayload(payload)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	log = s.log.WithFields(logrus.Fields{
		"payload": string(payload),
		"sig":     sig,
	})
	log.Debug("payload req received")

	sigBytes, err := hexutil.Decode(sig)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	pkBytes := s.managerPubkey.Bytes()
	verified, err := bls.VerifySignatureBytes(payloadHash, sigBytes, pkBytes[:])
	if err != nil || !verified {
		log.WithFields(logrus.Fields{
			"err":      err,
			"verified": verified,
		}).Warn("unable to verify signature")
		s.respondError(w, http.StatusBadRequest, ErrUnauthenticated.Error())
		return
	}

	getPayloadReq := new(arcadia.GetPayloadRequest)
	if err := json.Unmarshal(payload, getPayloadReq); err != nil {
		s.respondError(w, http.StatusBadRequest, ErrUnableToMarshalPayload.Error())
		return
	}

	getPayloadResp, err := s.arcadiaClient.GetPayload(getPayloadReq, sig)
	if err != nil {
		s.log.WithError(err).Warn("unable to get payload")
		s.respondError(w, http.StatusBadRequest, ErrUnableToGetPayload.Error())
		return
	}

	txs := make([]string, 0, len(getPayloadResp.Transactions))
	for _, otx := range getPayloadResp.Transactions {
		tx := new(types.Transaction)
		err := tx.UnmarshalBinary(otx)
		if err != nil {
			s.log.WithError(err).Warn("unable to unmarshal tx")
			s.respondError(w, http.StatusBadRequest, ErrUnableToGetPayload.Error())
			return
		}
		txs = append(txs, tx.Hash().Hex())
	}
	log.WithField("txs", txs).Debug("delivering txs to chain")

	s.respondOK(w, getPayloadResp)
}

func (s *SidecarService) handleGetRollupRegistered(w http.ResponseWriter, req *http.Request) {
	s.registrationL.RLock()
	defer s.registrationL.RUnlock()

	currentEpoch := s.seq.CurrentEpoch()

	if s.registrationEpoch == 0 || s.optOutEpoch > s.registrationEpoch || s.registrationEpoch > currentEpoch {
		s.log.Debugf("currentEpoch: %d, registrationEpoch: %d, optOutEpoch: %d", currentEpoch, s.registrationEpoch, s.optOutEpoch)
		s.respondError(w, http.StatusTooEarly, fmt.Sprintf("currentEpoch: %d, registrationEpoch: %d, optOutEpoch: %d", currentEpoch, s.registrationEpoch, s.optOutEpoch))
		return
	}

	s.respondOK(w, "rollup registered")
}
