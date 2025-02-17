package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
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
	GetRollupBlockCerts(ctx context.Context, chainID string, height uint64) (*common.RollupBlockCertInfo, error)
	CurrentEpoch() uint64
	Pubkey() []byte
	Parser() chain.Parser
}

var _ ISeqClient = (*SeqClient)(nil)

type SeqClient struct {
	logger *logrus.Entry

	srpc  *srpc.JSONRPCClient
	hrpc  *hrpc.JSONRPCClient
	wsCli *hrpc.WebSocketClient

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

func NewSeqClient(log *logrus.Entry, l2ChainID string, signer *bls.PrivateKey, uri string, networkID uint32, chainID ids.ID) (*SeqClient, error) {
	log.Info("initializing SEQ", "url", uri, "chainID", chainID, "sk", signer)
	hcli := hrpc.NewJSONRPCClient(uri)
	scli := srpc.NewJSONRPCClient(uri, networkID, chainID)
	parser, err := scli.Parser(context.TODO())
	if err != nil {
		return nil, err
	}

	wsCli, err := hrpc.NewWebSocketClient(uri, hrpc.DefaultHandshakeTimeout, pubsub.MaxPendingMessages, pubsub.MaxReadMessageSize)
	if err != nil {
		return nil, err
	}
	if err := wsCli.RegisterBlocks(); err != nil {
		return nil, err
	}

	stopSig := make(chan struct{})

	epochNumber, err := hcli.GetCurrentEpoch()
	if err != nil {
		return nil, err
	}

	signerPubkey := bls.PublicFromPrivateKey(signer)

	l2ChainIDBig, err := hexutil.DecodeBig(l2ChainID)
	if err != nil {
		return nil, err
	}
	namespace := binary.LittleEndian.AppendUint64(nil, l2ChainIDBig.Uint64())

	client := SeqClient{
		logger: log,

		srpc:   scli,
		hrpc:   hcli,
		wsCli:  wsCli,
		signer: signer,
		pubkey: signerPubkey,

		Namespace: namespace,

		parser:      parser,
		ChainID:     chainID,
		NetworkID:   networkID,
		epochNumber: epochNumber,

		stop: stopSig,
	}

	// keep track of head of SEQ, this is used for calculating `Slot` in SubmitBlock to Baton
	go func() {
		ctx := context.Background()
		for {
			select {
			case <-stopSig:
				log.Info("stopping as receiving stop signal")
				return
			default:
				bctx, cancel := context.WithTimeout(ctx, 3*SeqBlockTime)
				blk, _, _, _, err := wsCli.ListenBlock(bctx, parser)
				cancel()
				if err != nil {
					log.Error("unable to listen block", "err", err)
					continue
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

func (s *SeqClient) GetRollupBlockCerts(ctx context.Context, chainID string, height uint64) (*common.RollupBlockCertInfo, error) {
	log := s.logger.WithFields(logrus.Fields{
		"method": "GetRollupBlockCerts",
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
				return nil, fmt.Errorf("unable to fetch tob cert: %w", err)
			}

			tobCerts = append(tobCerts, tobCert)
		}
		return tobCerts, nil
	}

	prevCert, err := s.srpc.GetCertByChainInfo(ctx, chainID, height)
	if err != nil && !errors.Is(err, seqtypes.ErrCertNotExists) && !errors.Is(err, seqtypes.ErrCertChunkIDNotExists) {
		// some http error or db error on SEQ
		return nil, err
	} else if err != nil {
		log.WithError(err).Warn("unable to get previous rob cert")
	}
	cert, err := s.srpc.GetCertByChainInfo(ctx, chainID, height)
	if err != nil {
		// case: current RoB not exists but prev RoB exists, deliver ToBs in between nonce [prevRoB.ToBNonce+1, highestSettledToBNonce]
		if prevCert == nil && !errors.Is(err, seqtypes.ErrCertNotExists) && !errors.Is(err, seqtypes.ErrCertChunkIDNotExists) {
			// must be http error or db on SEQ is failing
			return nil, err
		}
		// both prevCert and curCert not exists, we consider this block is not managed by SEQ
		if prevCert == nil {
			return nil, fmt.Errorf("both certs for prev rob and this rob not exists")
		}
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

	// case: current rob exists
	if cert.ToBNonce > highestSettledToBNonce {
		// current rob is not settled, deliver tobs in range [prevCert.ToBNonce+1, highsetSettledToBNonce]
		sNonce := startToBNonce(prevCert, cert)
		tobCerts, err := collectToBCertsInRange(sNonce, cert.ToBNonce)
		if err != nil {
			return nil, err
		}
		return &common.RollupBlockCertInfo{
			RoBCert:  nil,
			ToBCerts: tobCerts,
		}, nil
	} else {
		// current rob is settled, deliver tobs in range [prevCert.ToBNonce+1, curCert.ToBNonce] plus this rob
		sNonce := startToBNonce(prevCert, cert)
		tobCerts, err := collectToBCertsInRange(sNonce, cert.ToBNonce)
		if err != nil {
			return nil, err
		}
		return &common.RollupBlockCertInfo{
			RoBCert:  cert,
			ToBCerts: tobCerts,
		}, nil
	}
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
	if err := s.wsCli.RegisterTx(tx); err != nil {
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
			txID, dErr, result, err := s.wsCli.ListenTx(ctx)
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
