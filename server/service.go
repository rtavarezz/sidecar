package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	seqtypes "github.com/AnomalyFi/nodekit-seq/types"
	"github.com/AnomalyFi/sidecar/arcadia"
	"github.com/AnomalyFi/sidecar/common"
	"github.com/AnomalyFi/sidecar/config"
	"github.com/AnomalyFi/sidecar/da"
	"github.com/AnomalyFi/sidecar/utils"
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

	ChainID       string
	ManagerPubkey *bls.PublicKey // for rollup registration & exits

	Mocking       bool
	SeqClient     ISeqClient
	DAClient      da.IDAClient
	ArcadiaClient arcadia.IArcadiaClient
}

// SidecarService - the sidecar service
type SidecarService struct {
	listenAddr string
	srv        *http.Server

	log           *logrus.Entry
	chainID       string
	managerPubkey *bls.PublicKey

	// TODO: the reboot situation is not implemented, should add later when we finishing up with e2e tests
	registrationEpoch uint64
	optOutEpoch       uint64
	registrationL     sync.RWMutex

	da            da.IDAClient
	seq           ISeqClient
	arcadiaClient arcadia.IArcadiaClient
}

// NewSidecarService created a new SidecarService
func NewSidecarService(opts SidecarServiceOpts) (*SidecarService, error) {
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

		da:            opts.DAClient,
		seq:           opts.SeqClient,
		arcadiaClient: opts.ArcadiaClient,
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
	r.HandleFunc(pathGetPayloadDA, s.handleGetPayloadFromDA).Methods(http.MethodPost)
	r.HandleFunc(pathRollupStatus, s.handleRollupStatus).Methods(http.MethodPost)

	r.Use(mux.CORSMethodMiddleware(r))
	r.Use(SignatureVerificationMiddleware(s.managerPubkey, ManagerSigHeader))
	loggedRouter := httplogger.LoggingMiddlewareLogrus(s.log, r)
	return loggedRouter
}

// SignatureVerificationMiddleware returns a mux middleware that verifies the signature of the request.
// The managerPubkey is the BLS public key to verify against, and sigHeader is the name of the header
// that contains the signature (e.g. "X-Manager-Signature").
func SignatureVerificationMiddleware(managerPubkey *bls.PublicKey, sigHeader string) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Get the signature from the header.
			sig := r.Header.Get(sigHeader)
			if sig == "" {
				http.Error(w, fmt.Sprintf("missing signature header %q", sigHeader), http.StatusBadRequest)
				return
			}

			// Read the request body.
			// NOTE: Reading the body here will consume it. We need to put it back for downstream handlers.
			payload, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, fmt.Sprintf("failed to read request body: %v", err), http.StatusBadRequest)
				return
			}
			// Restore the Body so it can be read by the next handler.
			r.Body = io.NopCloser(bytes.NewBuffer(payload))

			payloadHash, err := common.Sha256HashPayload(payload)
			if err != nil {
				http.Error(w, fmt.Sprintf("unable to calculate payloadHash: %v", err), http.StatusBadRequest)
				return
			}

			// Decode the hex-encoded signature.
			sigBytes, err := hexutil.Decode(sig)
			if err != nil {
				http.Error(w, fmt.Sprintf("invalid signature format: %v", err), http.StatusBadRequest)
				return
			}

			// Get the public key bytes.
			pkBytes := managerPubkey.Bytes()

			// Verify the signature.
			verified, err := bls.VerifySignatureBytes(payloadHash, sigBytes, pkBytes[:])
			if err != nil || !verified {
				http.Error(w, fmt.Sprintf("signature verification failed: verified=%t, error=%v", verified, err), http.StatusUnauthorized)
				return
			}

			// Attach the signature to the context for downstream handlers.
			ctx := context.WithValue(r.Context(), utils.SignatureContextKey, sig)
			r = r.WithContext(ctx)

			// If verified, proceed to the next handler.
			next.ServeHTTP(w, r)
		})
	}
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

	payload, err := io.ReadAll(req.Body)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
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

	payload, err := io.ReadAll(req.Body)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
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

	payload, err := io.ReadAll(req.Body)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	getPayloadReq := new(arcadia.GetPayloadRequest)
	if err := json.Unmarshal(payload, getPayloadReq); err != nil {
		s.respondError(w, http.StatusBadRequest, ErrUnableToMarshalPayload.Error())
		return
	}
	sig, _ := utils.GetSignatureFromContext(req.Context())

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

// handleRollupStatus handle status query from rollup sequencer to check if they are still managed by NodeKit
// no matter Arcadia is alive or dead, we only check if the epoch on SEQ is in range [registerationEpoch, optOutEpoch]
// this save us RTT from Arcadia to the sidecar, even if Arcadia id down, GetPayload call won't be able to fetch payload from Arcadia but
// first fetching blob id from SEQ then from DA to construct the txs
func (s *SidecarService) handleRollupStatus(w http.ResponseWriter, req *http.Request) {
	s.registrationL.RLock()
	defer s.registrationL.RUnlock()

	payload, err := io.ReadAll(req.Body)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	rollupStatusReq := new(common.RollupStatusRequest)
	if err := json.Unmarshal(payload, rollupStatusReq); err != nil {
		s.respondError(w, http.StatusBadRequest, ErrUnableToMarshalPayload.Error())
		return
	}
	rollupStatusResp := new(common.RollupStatusResponse)
	currentEpoch := s.seq.CurrentEpoch()
	if s.registrationEpoch == 0 || s.optOutEpoch > s.registrationEpoch || s.registrationEpoch > currentEpoch {
		s.log.Debugf("currentEpoch: %d, registrationEpoch: %d, optOutEpoch: %d", currentEpoch, s.registrationEpoch, s.optOutEpoch)
		rollupStatusResp.Status = common.RollupNotManagedByNodeKit
		s.respondOK(w, rollupStatusResp)
		return
	}
	rollupStatusResp.Status = common.RollupManagedByNodeKit
	s.respondOK(w, rollupStatusResp)
}

func (s *SidecarService) handleGetPayloadFromDA(w http.ResponseWriter, req *http.Request) {
	payload, err := io.ReadAll(req.Body)
	if err != nil {
		s.respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	getPayloadReq := new(common.GetPayloadRequest)
	if err := json.Unmarshal(payload, getPayloadReq); err != nil {
		s.respondError(w, http.StatusBadRequest, ErrUnableToMarshalPayload.Error())
		return
	}

	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rollupBlockCerts, err := s.seq.GetRollupBlockCerts(ctx, getPayloadReq.ChainID, getPayloadReq.BlockNumber)
	if errors.Is(err, common.ErrCannotFetchCurrentRoBCert) || errors.Is(err, seqtypes.ErrCertNotExists) || errors.Is(err, seqtypes.ErrCertChunkIDNotExists) {
		s.respondError(w, http.StatusNoContent, fmt.Sprintf("block not managed by NodeKit: %s", err.Error()))
		return
	} else if err != nil {
		s.respondError(w, http.StatusInternalServerError, fmt.Sprintf("unable to fetch related certs: %s", err.Error()))
		return
	}

	payloadTxs, err := s.da.GetPayloadByCerts(rollupBlockCerts)
	if err != nil {
		s.respondError(w, http.StatusInternalServerError, fmt.Sprintf("unable to fetch payload from DA: %s", err.Error()))
		return
	}

	getPayloadResp := new(common.GetPayloadResponse)
	getPayloadResp.Transactions = payloadTxs
	s.respondOK(w, getPayloadResp)
}
