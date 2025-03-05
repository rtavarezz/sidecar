package server

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	hactions "github.com/AnomalyFi/hypersdk/actions"
	"github.com/AnomalyFi/hypersdk/chain"
	"github.com/AnomalyFi/hypersdk/crypto/bls"
	"github.com/AnomalyFi/hypersdk/fees"
	"github.com/AnomalyFi/hypersdk/pubsub"
	hrpc "github.com/AnomalyFi/hypersdk/rpc"
	"github.com/AnomalyFi/hypersdk/utils"
	"github.com/AnomalyFi/nodekit-seq/actions"
	"github.com/AnomalyFi/nodekit-seq/auth"
	srpc "github.com/AnomalyFi/nodekit-seq/rpc"
	seqtypes "github.com/AnomalyFi/nodekit-seq/types"
	"github.com/AnomalyFi/sidecar/common"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/sirupsen/logrus"
)

type ISeqClient interface {
	RegisterRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error)
	OptOutRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error)
	RollupRegistrationInfo(ctx context.Context) (*hactions.RollupInfo, error)
	GetRollupBlockCerts(ctx context.Context, chainID string, height uint64, force bool) (*common.RollupBlockCertInfo, error)
	CurrentEpoch() uint64
	Pubkey() []byte
	Parser() chain.Parser
}

var _ ISeqClient = (*SeqClient)(nil)

type SeqClientConfig struct {
	Logger *logrus.Entry

	L2ChainID string
	Signer    *bls.PrivateKey

	SEQURL                string
	SEQNetworkID          uint32
	SEQChainID            ids.ID
	SEQListenBlockTimeout time.Duration
}

type SeqClient struct {
	cfg    *SeqClientConfig
	logger *logrus.Entry

	srpc  *srpc.JSONRPCClient
	hrpc  *hrpc.JSONRPCClient
	wsCli atomic.Pointer[hrpc.WebSocketClient]

	signer *bls.PrivateKey
	pubkey *bls.PublicKey

	blockHead  *chain.StatefulBlock
	blockHeadL sync.RWMutex

	epochNumber uint64

	// ETH Chain related
	Namespace []byte // ChainID bytes

	// SEQ related
	parser    chain.Parser
	ChainID   ids.ID
	NetworkID uint32

	stop chan struct{}
}

func NewSeqClient(cfg *SeqClientConfig) (*SeqClient, error) {
	cfg.Logger = cfg.Logger.WithField("actor", "seqClient")

	cfg.Logger.Info("initializing SEQ", "url", cfg.SEQURL, "chainID", cfg.SEQChainID, "sk", cfg.Signer)
	hcli := hrpc.NewJSONRPCClient(cfg.SEQURL)
	scli := srpc.NewJSONRPCClient(cfg.SEQURL, cfg.SEQNetworkID, cfg.SEQChainID)
	parser, err := scli.Parser(context.TODO())
	if err != nil {
		return nil, err
	}

	stopSig := make(chan struct{})

	epochNumber, err := hcli.GetCurrentEpoch()
	if err != nil {
		return nil, err
	}

	signerPubkey := bls.PublicFromPrivateKey(cfg.Signer)

	l2ChainIDBig, err := hexutil.DecodeBig(cfg.L2ChainID)
	if err != nil {
		return nil, err
	}
	namespace := binary.LittleEndian.AppendUint64(nil, l2ChainIDBig.Uint64())

	client := SeqClient{
		cfg:    cfg,
		logger: cfg.Logger,

		srpc:   scli,
		hrpc:   hcli,
		wsCli:  atomic.Pointer[hrpc.WebSocketClient]{},
		signer: cfg.Signer,
		pubkey: signerPubkey,

		Namespace: namespace,

		parser:      parser,
		ChainID:     cfg.SEQChainID,
		NetworkID:   cfg.SEQNetworkID,
		epochNumber: epochNumber,

		stop: stopSig,
	}

	if err := client.instantiateWSClient(); err != nil {
		return nil, err
	}

	// keep track of head of SEQ, this is used for calculating `Slot` in SubmitBlock to Baton
	go func() {
		ctx := context.Background()
		// TODO: possibly can be replaced by a ratelimiter
		var lastLitenBlockAt time.Time
		for {
			select {
			case <-stopSig:
				cfg.Logger.Info("stopping as receiving stop signal")
				return
			default:
				if time.Since(lastLitenBlockAt) < 500*time.Millisecond {
					continue
				}

				wsCli := client.wsCli.Load()

				lastLitenBlockAt = time.Now()
				bctx, cancel := context.WithTimeout(ctx, cfg.SEQListenBlockTimeout)
				blk, _, _, _, err := wsCli.ListenBlock(bctx, parser)
				cancel()

				switch err {
				case nil:
				case context.Canceled:
					fallthrough
				case context.DeadlineExceeded:
					cfg.Logger.WithError(err).Error("context cancelled on listening block")
					continue
				default:
					client.logger.WithError(err).Error("error listening block")
					if err := client.instantiateWSClient(); err != nil {
						cfg.Logger.WithError(err).Error("unable to instantiate ws client")
					}
				}

				client.blockHeadL.Lock()
				client.blockHead = blk
				client.epochNumber = blk.Hght / 6
				client.blockHeadL.Unlock()
			}
		}
	}()

	return &client, nil
}

func (s *SeqClient) CurrentEpoch() uint64 {
	s.blockHeadL.Lock()
	defer s.blockHeadL.Unlock()

	return s.epochNumber
}

func (s *SeqClient) RollupRegistrationInfo(ctx context.Context) (*hactions.RollupInfo, error) {
	return s.srpc.GetRollupInfo(ctx, s.Namespace)
}

func (s *SeqClient) SeqHead() *chain.StatefulBlock {
	s.blockHeadL.Lock()
	defer s.blockHeadL.Unlock()

	return s.blockHead
}

func (s *SeqClient) NamespaceExists() bool {
	return len(s.Namespace) != 0
}

func (s *SeqClient) SetNamespace(namespace []byte) {
	s.Namespace = namespace
}

func (s *SeqClient) RegisterRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error) {
	parser := s.parser

	unitPrices, err := s.hrpc.UnitPrices(ctx, true)
	if err != nil {
		return ids.Empty, 0, err
	}

	s.blockHeadL.RLock()
	entranceEpoch := s.epochNumber + EpochAmortization
	s.blockHeadL.RUnlock()

	pubkey := s.pubkey
	rsender := auth.NewBLSAddress(pubkey)

	act := actions.RollupRegistration{
		Info: hactions.RollupInfo{
			FeeRecipient:        registration.FeeReceipient,
			Namespace:           registration.Namespace,
			AuthoritySEQAddress: rsender,
			SequencerPublicKey:  s.Pubkey(),
			StartEpoch:          entranceEpoch,
			ExitEpoch:           0,
		},
		Namespace: registration.Namespace,
		OpCode:    actions.CreateRollup,
	}

	now := time.Now().UnixMilli()
	authFactory := auth.NewBLSFactory(s.signer)

	actionRegistry, authRegistry := parser.Registry()

	maxUnits, _, err := chain.EstimateUnits(parser.Rules(now), []chain.Action{&act}, authFactory)
	if err != nil {
		return ids.Empty, 0, err
	}
	maxFee, err := fees.MulSum(unitPrices, maxUnits)
	if err != nil {
		return ids.Empty, 0, err
	}
	base := &chain.Base{
		Timestamp: utils.UnixRMilli(now, parser.Rules(now).GetValidityWindow()),
		ChainID:   s.ChainID,
		MaxFee:    maxFee,
	}

	tx := chain.NewTx(base, []chain.Action{&act})
	tx, err = tx.Sign(authFactory, actionRegistry, authRegistry)
	if err != nil {
		s.logger.WithError(err).Debug("unable to sign tx")
		return ids.Empty, 0, err
	}

	txID, result, err := s.submitAndWaitTx(ctx, tx)
	if err != nil {
		s.logger.WithError(err).Debug("unable to submit & wait tx")
		return ids.Empty, 0, err
	}

	if !result.Success || len(result.Error) != 0 {
		err := fmt.Errorf("tx failed: %s", string(result.Error))
		return txID, 0, err
	}

	return txID, entranceEpoch, nil
}

func (s *SeqClient) OptOutRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error) {
	parser := s.parser

	unitPrices, err := s.hrpc.UnitPrices(ctx, true)
	if err != nil {
		return ids.Empty, 0, err
	}

	s.blockHeadL.RLock()
	entranceEpoch := s.epochNumber + EpochAmortization
	s.blockHeadL.RUnlock()

	pubkey := s.pubkey
	rsender := auth.NewBLSAddress(pubkey)

	act := actions.RollupRegistration{
		Info: hactions.RollupInfo{
			FeeRecipient:        registration.FeeReceipient,
			Namespace:           registration.Namespace,
			AuthoritySEQAddress: rsender,
			SequencerPublicKey:  s.Pubkey(),
			ExitEpoch:           entranceEpoch,
		},
		Namespace: registration.Namespace,
		OpCode:    actions.ExitRollup,
	}

	now := time.Now().UnixMilli()
	authFactory := auth.NewBLSFactory(s.signer)

	actionRegistry, authRegistry := parser.Registry()

	maxUnits, _, err := chain.EstimateUnits(parser.Rules(now), []chain.Action{&act}, authFactory)
	if err != nil {
		return ids.Empty, 0, err
	}
	maxFee, err := fees.MulSum(unitPrices, maxUnits)
	if err != nil {
		return ids.Empty, 0, err
	}
	base := &chain.Base{
		Timestamp: utils.UnixRMilli(now, parser.Rules(now).GetValidityWindow()),
		ChainID:   s.ChainID,
		MaxFee:    maxFee,
	}

	tx := chain.NewTx(base, []chain.Action{&act})
	tx, err = tx.Sign(authFactory, actionRegistry, authRegistry)
	if err != nil {
		s.logger.WithError(err).Debug("unable to sign tx")
		return ids.Empty, 0, err
	}

	txID, result, err := s.submitAndWaitTx(ctx, tx)
	if err != nil {
		s.logger.WithError(err).Debug("unable to submit & wait tx")
		return ids.Empty, 0, err
	}

	if !result.Success || len(result.Error) != 0 {
		err := fmt.Errorf("tx failed: %s", string(result.Error))
		return txID, 0, err
	}

	return txID, entranceEpoch, err
}

func (s *SeqClient) GetRollupBlockCerts(ctx context.Context, chainID string, height uint64, force bool) (*common.RollupBlockCertInfo, error) {
	log := s.logger.WithFields(logrus.Fields{
		"chainID": chainID,
		"height":  height,
		"force":   force,
	})

	highestSettledToBNonce, err := s.srpc.GetHighestSettledToBNonce(ctx)
	if err != nil {
		return nil, err
	}

	startToBNonce := func(pCert *seqtypes.DACertInfo, cCert *seqtypes.DACertInfo) uint64 {
		if pCert == nil {
			return highestSettledToBNonce
		} else {
			return pCert.ToBNonce + 1
		}
	}

	collectToBCertsInRange := func(startToBNonce, endToBNonce uint64) ([]*seqtypes.DACertInfo, error) {
		tobCerts := make([]*seqtypes.DACertInfo, 0, endToBNonce-startToBNonce+1)
		for nonce := startToBNonce; nonce <= endToBNonce; nonce++ {
			tobCert, err := s.srpc.GetCertByChainInfo(ctx, seqtypes.ToBChainID, nonce)
			if err != nil {
				return nil, fmt.Errorf("unable to fetch tob cert at nonce %d: %w", nonce, err)
			}

			tobCerts = append(tobCerts, tobCert)
		}
		return tobCerts, nil
	}

	// GetCertByChainInfo will return nil if chunkID related to the chainID & height is not found in db
	prevCert, err := s.srpc.GetCertByChainInfo(ctx, chainID, height-1)
	if err != nil {
		// must be db error or faulty node since if coressponding cert not exists, it should return nil instead of error
		log.WithError(err).Debug("error getting prev RoB cert")
		return nil, err
	}
	curCert, err := s.srpc.GetCertByChainInfo(ctx, chainID, height)
	if err != nil {
		log.WithError(err).Debug("error getting current RoB cert")
		return nil, err
	}

	// TODO: certain info about the managed block heights range should be managed on SEQ
	// allow derivation pipeline to retry, when safe head is close to unsafe head
	// tx to update the current rob cert may not yet included on SEQ
	// as long as Arcadia is alive, we set force to be false
	if curCert == nil && !force {
		return nil, common.ErrCurRoBCertNotExists
	}

	// both certs are nil, not managed by SEQ
	if prevCert == nil && curCert == nil {
		return nil, nil
	}

	// case: current RoB not exists but prev RoB exists, deliver ToBs in between nonce [prevRoB.ToBNonce+1, highestSettledToBNonce]
	if prevCert != nil && curCert == nil {
		// current rob not exists, fetch all the certs of the tob chunks
		tobCerts, err := collectToBCertsInRange(prevCert.ToBNonce+1, highestSettledToBNonce)
		if err != nil {
			return nil, err
		}
		return &common.RollupBlockCertInfo{
			RoBCert:  nil,
			ToBCerts: tobCerts,
		}, nil
	}

	// case: both robs exist
	if curCert.ToBNonce > highestSettledToBNonce {
		log.WithFields(logrus.Fields{
			"robToBNonce":            curCert.ToBNonce,
			"highestSettledToBNonce": highestSettledToBNonce,
		}).Debug("rob cert nonce higher than settled")
		return nil, common.ErrRoBNotSettled
	}

	sNonce := startToBNonce(prevCert, curCert)
	tobCerts, err := collectToBCertsInRange(sNonce, curCert.ToBNonce)
	if err != nil {
		return nil, err
	}
	return &common.RollupBlockCertInfo{
		RoBCert:  curCert,
		ToBCerts: tobCerts,
	}, nil
}

func (s *SeqClient) Epoch() uint64 {
	s.blockHeadL.RLock()
	defer s.blockHeadL.RUnlock()

	return s.epochNumber
}

func (s *SeqClient) Pubkey() []byte {
	pubkeyBytes := s.pubkey.Compress()
	return pubkeyBytes
}

func (s *SeqClient) submitAndWaitTx(ctx context.Context, tx *chain.Transaction) (ids.ID, *chain.Result, error) {
	wsCli := s.wsCli.Load()

	if err := wsCli.RegisterTx(tx); err != nil {
		s.logger.WithError(err).Debug("unable to send tx")
		return ids.Empty, nil, err
	}
	s.logger.WithField("txID", tx.ID().String()).Info("registration submitted")

	var res *chain.Result
listenTx:
	for {
		select {
		case <-ctx.Done():
			err := fmt.Errorf("timeout on waiting tx: %w", ctx.Err())
			s.logger.WithError(err).Debug("time out waiting on tx")
			return ids.Empty, nil, err
		default:
			txID, dErr, result, err := wsCli.ListenTx(ctx)
			if dErr != nil {
				return ids.Empty, nil, dErr
			}
			if err != nil {
				return ids.Empty, nil, err
			}
			if txID == tx.ID() {
				res = result
				break listenTx
			}
		}
	}

	return tx.ID(), res, nil
}

func (s *SeqClient) Parser() chain.Parser {
	return s.parser
}

func (s *SeqClient) instantiateWSClient() error {
	wsCli, err := hrpc.NewWebSocketClient(s.cfg.SEQURL, hrpc.DefaultHandshakeTimeout, pubsub.MaxPendingMessages, pubsub.MaxReadMessageSize)
	if err != nil {
		return err
	}
	if err := wsCli.RegisterBlocks(); err != nil {
		return err
	}

	s.wsCli.Store(wsCli)
	return nil
}
