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
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/AnomalyFi/hypersdk/codec"
	"github.com/AnomalyFi/nodekit-seq/actions"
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

	ChainID string
	// this manager pubkey should be the same as the rollup sequencer pubkey
	ManagerPubkey *bls.PublicKey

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

	// TODO: persist this
	registrationHeight uint64
	latestHeight       uint64

	// TODO: the reboot situation is not implemented, should track the NodeKit managed ranges on SEQ
	registrationEpoch uint64
	optOutEpoch       uint64

	arcadiaDownTime *time.Time
	arcadiaDown     atomic.Bool

	da            da.IDAClient
	seq           ISeqClient
	arcadiaClient arcadia.IArcadiaClient

	l sync.RWMutex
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

	if opts.ArcadiaClient.Ping() != nil {
		return nil, err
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
	s.l.Lock()
	s.optOutEpoch = 0
	s.registrationEpoch = epoch
	s.l.Unlock()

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

	s.l.Lock()
	s.registrationEpoch = 0
	s.optOutEpoch = epoch
	s.l.Unlock()

	s.respondOK(w, common.RollupOptOutResponse{
		TxID:  txID,
		Epoch: epoch,
	})
}

func (s *SidecarService) handleGetPayload(w http.ResponseWriter, req *http.Request) {
	log := s.log.WithField("method", "getPayload")
	log.Debug("getPayload request starts")

	s.l.RLock()
	registered := s.registrationEpoch != 0
	optOutEpoch := s.optOutEpoch
	regEpoch := s.registrationEpoch
	s.l.RUnlock()

	currentEpoch := s.seq.CurrentEpoch()
	// check timing
	if !s.arcadiaDown.Load() && (!registered || currentEpoch < regEpoch || (optOutEpoch != 0 && currentEpoch > optOutEpoch)) {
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
	getPayloadReq := new(common.GetPayloadRequest)
	if err := json.Unmarshal(payload, getPayloadReq); err != nil {
		s.respondError(w, http.StatusBadRequest, ErrUnableToMarshalPayload.Error())
		return
	}
	log = log.WithFields(logrus.Fields{
		"chainID":     getPayloadReq.ChainID,
		"blockNumber": getPayloadReq.BlockNumber,
	})

	// if arcadia is down, fallback to local production
	if s.arcadiaDown.Load() {
		// payload may still managed by NodeKit, try fetching from DA
		if getPayloadReq.BlockNumber == s.latestHeight+1 {
			payloadTxsDA, err := s.getPayloadFromDA(context.TODO(), getPayloadReq, true)
			if err == nil {
				s.log.Debug("found payload txs on DA, delivering")
				s.respondOK(w, &arcadia.GetPayloadResponse{
					Transactions: payloadTxsDA,
				})
				return
			}
		}

		err = errors.New("arcadia is down, falling back to local production")
		s.log.Debug(err.Error())
		s.respondError(w, http.StatusTooEarly, err.Error())
		return
	}

	sig, _ := utils.GetSignatureFromContext(req.Context())

	getPayloadResp, err := s.arcadiaClient.GetPayload(&arcadia.GetPayloadRequest{
		ChainID:     getPayloadReq.ChainID,
		BlockNumber: getPayloadReq.BlockNumber,
	}, sig)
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

	s.l.Lock()
	s.latestHeight = getPayloadReq.BlockNumber
	if s.registrationHeight == 0 {
		s.registrationHeight = getPayloadReq.BlockNumber
	}
	log.WithFields(logrus.Fields{
		"latestHeight":       getPayloadReq.BlockNumber,
		"registrationHeight": s.registrationHeight,
	}).Debug("updating managed heights info")
	s.l.Unlock()

	s.respondOK(w, getPayloadResp)
}

// handleRollupStatus handle status query from rollup sequencer to check if they are still managed by NodeKit
// no matter Arcadia is alive or dead, we only check if the epoch on SEQ is in range [registerationEpoch, optOutEpoch]
// this save us RTT from Arcadia to the sidecar, even if Arcadia id down, GetPayload call won't be able to fetch payload from Arcadia but
// first fetching blob id from SEQ then from DA to construct the txs
func (s *SidecarService) handleRollupStatus(w http.ResponseWriter, req *http.Request) {
	s.l.RLock()
	defer s.l.RUnlock()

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
	// override chainID
	getPayloadReq.ChainID = s.chainID

	log := s.log.WithFields(logrus.Fields{
		"method":  "handleGetPayloadFromDA",
		"chainID": s.chainID,
		"height":  getPayloadReq.BlockNumber,
	})
	log.Debug("receiving GetPayloadDA call")

	if !s.heightManagedByNodekit(getPayloadReq.BlockNumber) {
		s.respondError(w, http.StatusNoContent, "height not in range")
		return
	}

	// force querying certs from SEQ without retrying when the current rob cert is nil
	// the intuition of this is, we "sleep" a grace period letting txs from Arcadia in SEQ mempool to be included
	force := false
	s.l.Lock()
	if s.arcadiaDownTime == nil && s.arcadiaClient.Ping() == nil {
		s.arcadiaDownTime = nil
	} else {
		if s.arcadiaDownTime == nil {
			now := time.Now()
			s.arcadiaDownTime = &now
			s.arcadiaDown.Store(true)
			log.WithField("now", now).Info("arcadia down, setting arcadia down time to now")
			s.respondError(w, http.StatusTooEarly, "arcadia down")
			s.l.Unlock()

			// send optout tx to SEQ
			go func() {
				_, epoch, err := s.seq.OptOutRollup(context.TODO(), &common.RollupRegistration{
					FeeReceipient:   codec.EmptyAddress,
					SequencerPubkey: []byte("annihilated"),
					Namespace:       actions.DefaultNMTNamespace,
				})
				s.log.Debug("opting out rollup as arcadia failure")
				retry := 0
				for err != nil {
					if retry > 10 {
						s.log.Debugf("retried opting out %d times, all failed, exiting", retry)
						return
					}

					retry++
					s.log.Debugf("opting out rollup as arcadia failure, retry: %d", retry)
					_, epoch, err = s.seq.OptOutRollup(context.TODO(), &common.RollupRegistration{
						FeeReceipient:   codec.EmptyAddress,
						SequencerPubkey: []byte("annihilated"),
						Namespace:       actions.DefaultNMTNamespace,
					})
				}

				s.l.Lock()
				defer s.l.Unlock()
				s.optOutEpoch = epoch
			}()
			return
		} else {
			if time.Since(*s.arcadiaDownTime) > common.TxInclusionGracePeriod {
				force = true
				log.Info("SEQ tx grace period passed, forcing certs querying")
			} else {
				log.WithFields(logrus.Fields{
					"now":           time.Now(),
					"arcadiaDownAt": *s.arcadiaDownTime,
				}).Debug("arcadia down, in grace period of waiting txs to land on SEQ")
				s.respondError(w, http.StatusTooEarly, fmt.Sprintf("in grace period of waiting txs from Arcadia land on SEQ: %s", err.Error()))
				s.l.Unlock()
				return
			}
		}
	}
	s.l.Unlock()

	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, common.PayloadDAConstructionDuration)
	defer cancel()

	payloadTxs, err := s.getPayloadFromDA(ctx, getPayloadReq, force)
	if err != nil {
		log.WithError(err).Debug("unable to fetch payload")
		s.respondError(w, http.StatusInternalServerError, fmt.Sprintf("unable to fetch payload from DA: %s", err.Error()))
		return
	}

	getPayloadResp := new(common.GetPayloadResponse)
	getPayloadResp.Transactions = payloadTxs
	s.respondOK(w, getPayloadResp)
}

func (s *SidecarService) heightManagedByNodekit(height uint64) bool {
	s.l.RLock()
	defer s.l.RUnlock()

	if s.registrationHeight == 0 {
		return false
	}

	// [registrationHeight, lastSeenHeight+1], in case arcadia is down and there are txs in some ToBs to fetch from
	return height >= s.registrationHeight && height <= s.latestHeight+1
}
