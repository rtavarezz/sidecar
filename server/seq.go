package server

import (
	"context"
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
	"github.com/AnomalyFi/sidecar/common"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/sirupsen/logrus"
)

type ISeqClient interface {
	RegisterRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error)
	OptOutRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error)
	CurrentEpoch() uint64
	Pubkey() []byte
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
	blockHeadL sync.Mutex

	proposer  *hrpc.Validator
	proposerL sync.Mutex

	epochNumber  uint64
	epochNumberL sync.RWMutex

	epochL sync.Mutex

	// ETH Chain related
	Namespace []byte // ChainID bytes

	// SEQ related
	parser        chain.Parser
	ChainID       ids.ID
	NetworkID     uint32
	BuilderPubKey []byte

	stop chan struct{}
}

func NewSeqClient(log *logrus.Entry, signer *bls.PrivateKey, uri string, networkID uint32, chainID ids.ID) (*SeqClient, error) {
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
	ctx := context.Background()
	ctx, cancel := context.WithDeadline(ctx, time.Now().Add(3*time.Second))
	defer cancel()

	epochNumber, err := hcli.GetCurrentEpoch()
	if err != nil {
		return nil, err
	}

	builderPubKey, err := scli.GetBuilder(ctx, epochNumber)
	if err != nil {
		return nil, err
	}

	signerPubkey := bls.PublicFromPrivateKey(signer)

	client := SeqClient{
		logger: log,

		srpc:   scli,
		hrpc:   hcli,
		wsCli:  wsCli,
		signer: signer,
		pubkey: signerPubkey,
		// TODO: Add namespace?
		Namespace: nil,

		parser:        parser,
		ChainID:       chainID,
		NetworkID:     networkID,
		BuilderPubKey: *builderPubKey,
		epochNumber:   epochNumber,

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
				client.blockHeadL.Unlock()
				// TODO: Add SEQ ws method to listen to auction transaction and track epoch changes?
				if blk.Hght%6 == 0 {
					client.epochL.Lock()
					client.epochNumber++
					builderPubKey, err := client.srpc.GetBuilder(ctx, client.epochNumber)
					client.BuilderPubKey = *builderPubKey
					if err != nil {
						log.Error("unable to get builder", "err", err)
					}
					client.epochL.Unlock()
				}

				// query next proposer on receiving a new block, this save us time while we do computing during round trip
				nextProposer, err := client.nextProposer(ctx, blk.Hght+1)
				client.proposerL.Lock()
				if err != nil {
					client.proposer = nil // set next proposer to nil to notify the ToB block built on top of this is invalid
					log.Error("unable to fetch next proposer", "err", err)
				} else {
					client.proposer = nextProposer
				}
				client.proposerL.Unlock()
			}
		}
	}()

	return &client, nil
}

func (s *SeqClient) GetBuilder() []byte {
	s.epochL.Lock()
	defer s.epochL.Unlock()

	return s.BuilderPubKey
}

func (s *SeqClient) CurrentEpoch() uint64 {
	s.epochL.Lock()
	defer s.epochL.Unlock()

	return s.epochNumber
}

// TODO: update this to query SEQ API instead
// func (s *SeqClient) IsEpochExited(epoch uint64) int {
// 	s.epochL.Lock()
// 	defer s.epochL.Unlock()

// 	count, ok := s.epochMap.Get(epoch)
// 	if ok {
// 		return count
// 	}

// 	return 0
// }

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

func (s *SeqClient) NextProposer(ctx context.Context) *hrpc.Validator {
	s.proposerL.Lock()
	defer s.proposerL.Unlock()

	return s.proposer
}

func (s *SeqClient) nextProposer(ctx context.Context, height uint64) (*hrpc.Validator, error) {
	return s.hrpc.NextProposer(ctx, height)
}

func (s *SeqClient) RegisterRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error) {
	parser := s.parser

	unitPrices, err := s.hrpc.UnitPrices(ctx, true)
	if err != nil {
		return ids.Empty, 0, err
	}

	s.epochNumberL.RLock()
	entranceEpoch := s.epochNumber + EpochAmortization
	s.epochNumberL.RUnlock()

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

	return txID, entranceEpoch, err
}

func (s *SeqClient) OptOutRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error) {
	parser := s.parser

	unitPrices, err := s.hrpc.UnitPrices(ctx, true)
	if err != nil {
		return ids.Empty, 0, err
	}

	s.epochNumberL.RLock()
	entranceEpoch := s.epochNumber + EpochAmortization
	s.epochNumberL.RUnlock()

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

func (s *SeqClient) Epoch() uint64 {
	s.epochNumberL.RLock()
	defer s.epochNumberL.RUnlock()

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
