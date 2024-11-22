package server

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/AnomalyFi/anchor/common"
	hactions "github.com/AnomalyFi/hypersdk/actions"
	"github.com/AnomalyFi/hypersdk/chain"
	"github.com/AnomalyFi/hypersdk/crypto/ed25519"
	"github.com/AnomalyFi/hypersdk/fees"
	"github.com/AnomalyFi/hypersdk/pubsub"
	hrpc "github.com/AnomalyFi/hypersdk/rpc"
	"github.com/AnomalyFi/hypersdk/utils"
	"github.com/AnomalyFi/nodekit-seq/actions"
	"github.com/AnomalyFi/nodekit-seq/auth"
	srpc "github.com/AnomalyFi/nodekit-seq/rpc"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ethereum/go-ethereum/log"
)

type SeqClient struct {
	srpc  *srpc.JSONRPCClient
	hrpc  *hrpc.JSONRPCClient
	wsCli *hrpc.WebSocketClient

	signer ed25519.PrivateKey

	blockHead  *chain.StatefulBlock
	blockHeadL sync.Mutex

	proposer  *hrpc.NextProposerReply
	proposerL sync.Mutex

	epochNumber  uint64
	epochNumberL sync.RWMutex
	// TODO: is it epoch, num of exits or epoch, bool for if an exited occurred?
	// feel like we need a counter to see how many exits occurred at epoch or no?
	epochMap *ShardedMap[uint64, int]
	epochL   sync.Mutex

	// ETH Chain related
	Namespace []byte // ChainID bytes

	// SEQ related
	parser        chain.Parser
	ChainID       ids.ID
	NetworkID     uint32
	BuilderPubKey []byte

	stop chan struct{}
}

func NewSeqClient(signer ed25519.PrivateKey, uri string, networkID uint32, chainID ids.ID) (*SeqClient, error) {
	log.Info("initializing SEQ", "url", uri, "chainID", chainID, "sk", signer)
	hashFn := func(key uint64) uint64 { return key }
	// TODO: double check map below, unsure on size and numShards
	epochMap := NewShardedMap[uint64, int](1024, 16, hashFn)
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
	ctx, _ = context.WithDeadline(ctx, time.Now().Add(3*time.Second))

	epochNumber, err := hcli.GetCurrentEpoch()
	if err != nil {
		return nil, err
	}

	builderPubKey, err := scli.GetBuilder(ctx, epochNumber)
	if err != nil {
		return nil, err
	}

	client := SeqClient{
		srpc:   scli,
		hrpc:   hcli,
		wsCli:  wsCli,
		signer: signer,
		// TODO: Add namespace?
		Namespace: nil,

		parser:        parser,
		ChainID:       chainID,
		NetworkID:     uint32(networkID),
		BuilderPubKey: *builderPubKey,
		epochNumber:   epochNumber,
		epochMap:      epochMap,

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
				bctx, cancel := context.WithTimeout(ctx, 2*time.Second)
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
					client.epochNumber += 1
					builderPubKey, err := client.srpc.GetBuilder(ctx, client.epochNumber)
					client.BuilderPubKey = *builderPubKey
					if err != nil {
						log.Error("unable to get builder", "err", err)
					}
					client.epochL.Unlock()
				}

				// query next proposer on receiving a new block, this save us time while we do compuating during round trip
				nextProposer, err := client.nextProposer(ctx, blk.Hght+1)
				client.proposerL.Lock()
				if err != nil {
					client.proposer = nil // set next proposer to nil to notify the ToB block built on top of this is invalid
					log.Error("unable to fetch next proposer", "err", err)
				} else {
					client.proposer = nextProposer
				}
				log.Info("setting proposer", "proposer", nextProposer.NodeID.String())
				client.proposerL.Unlock()
			}
		}
	}()

	return &client, nil
}

// TODO: this first version is only checking if we are exited for the current epoch but this needs to happen ahead of time instead.
// Updated version for checking ahead of time, assuming checkEpoch is the epoch to check for
func (s *SeqClient) IsExited(checkEpoch uint64) (bool, error) {
	if checkEpoch < 2 {
		return false, fmt.Errorf("cannot check epoch. Allowed exits only at n >= 2(epoch - n)")
	}
	ctx := context.Background()

	s.epochL.Lock()
	defer s.epochL.Unlock()
	currEpoch := s.CurrentEpoch()

	for i := uint64(2); i <= checkEpoch; i++ {
		checkEpoch = currEpoch - i
		if s.CheckCache(checkEpoch) {
			return true, nil
		}

		info, err := s.srpc.GetEpochExits(ctx, currEpoch)
		if err != nil {
			log.Error("unable to get epoch exits", "err", err)
			return false, err
		}

		for _, exit := range info.Exits {
			if bytes.Equal(exit.Namespace, s.Namespace) && currEpoch == exit.Epoch {
				return true, nil
			}
		}
	}

	return false, nil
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

func (s *SeqClient) CheckCache(epoch uint64) bool {
	_, ok := s.epochMap.Get(epoch)
	return ok
}

func (s *SeqClient) MarkEpochExit(epoch uint64) {
	s.epochL.Lock()
	defer s.epochL.Unlock()

	count, ok := s.epochMap.Get(epoch)
	if ok {
		s.epochMap.Put(epoch, count+1)
	} else {
		s.epochMap.Put(epoch, 1)
	}
}

func (s *SeqClient) IsEpochExited(epoch uint64) int {
	s.epochL.Lock()
	defer s.epochL.Unlock()

	count, ok := s.epochMap.Get(epoch)
	if ok {
		return count
	}

	return 0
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

func (s *SeqClient) NextProposer(ctx context.Context) *hrpc.NextProposerReply {
	s.proposerL.Lock()
	defer s.proposerL.Unlock()

	return s.proposer
}

func (s *SeqClient) nextProposer(ctx context.Context, height uint64) (*hrpc.NextProposerReply, error) {
	return s.hrpc.NextProposer(ctx, height)
}

func (s *SeqClient) RegisterRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, error) {
	parser := s.parser

	unitPrices, err := s.hrpc.UnitPrices(ctx, true)
	if err != nil {
		return ids.Empty, err
	}

	pubkey := s.signer.PublicKey()
	rsender := auth.NewED25519Address(pubkey)

	act := actions.RollupRegistration{
		Info: hactions.RollupInfo{
			FeeRecipient: registration.FeeReceipient,
			Namespace:    registration.Namespace,
			// TODO: what is this?
			AuthoritySEQAddress: rsender,
		},
		StartEpoch: s.epochNumber,
		Namespace:  registration.Namespace,
		OpCode:     actions.CreateRollup,
	}

	now := time.Now().UnixMilli()
	authFactory := auth.NewED25519Factory(s.signer)

	actionRegistry, authRegistry := parser.Registry()

	// TODO: a fix for RollupRegistration action on SEQ is needed
	maxUnits, _, err := chain.EstimateUnits(parser.Rules(now), []chain.Action{act}, authFactory)
	if err != nil {
		return ids.Empty, err
	}
	maxFee, err := fees.MulSum(unitPrices, maxUnits)
	if err != nil {
		return ids.Empty, err
	}
	base := &chain.Base{
		Timestamp: utils.UnixRMilli(now, parser.Rules(now).GetValidityWindow()),
		ChainID:   s.ChainID,
		MaxFee:    maxFee,
	}

	tx := chain.NewTx(base, []chain.Action{act})
	tx, err = tx.Sign(authFactory, actionRegistry, authRegistry)
	if err != nil {
		return ids.Empty, err
	}

	txRaw, err := chain.MarshalTxs([]*chain.Transaction{tx})
	if err != nil {
		return ids.Empty, err
	}

	return s.hrpc.SubmitTx(ctx, txRaw)
}

func (s *SeqClient) OptOutRollup(ctx context.Context, registration *common.RollupRegistration) (ids.ID, uint64, error) {
	s.epochNumberL.RLock()
	entranceEpochNumber := s.epochNumber
	s.epochNumberL.RUnlock()
	parser := s.parser

	unitPrices, err := s.hrpc.UnitPrices(ctx, true)
	if err != nil {
		return ids.Empty, 0, err
	}

	pubkey := s.signer.PublicKey()
	rsender := auth.NewED25519Address(pubkey)

	act := actions.RollupRegistration{
		Info: hactions.RollupInfo{
			FeeRecipient: registration.FeeReceipient,
			Namespace:    registration.Namespace,
			// TODO: what is this?
			AuthoritySEQAddress: rsender,
		},
		// if this epoch number is accepted, then the rollup will after next epoch
		StartEpoch: entranceEpochNumber,
		Namespace:  registration.Namespace,
		OpCode:     actions.DeleteRollup,
	}

	now := time.Now().UnixMilli()
	authFactory := auth.NewED25519Factory(s.signer)

	actionRegistry, authRegistry := parser.Registry()

	// TODO: a fix for RollupRegistration action on SEQ is needed
	maxUnits, _, err := chain.EstimateUnits(parser.Rules(now), []chain.Action{act}, authFactory)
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

	tx := chain.NewTx(base, []chain.Action{act})
	tx, err = tx.Sign(authFactory, actionRegistry, authRegistry)
	if err != nil {
		return ids.Empty, 0, err
	}

	txRaw, err := chain.MarshalTxs([]*chain.Transaction{tx})
	if err != nil {
		return ids.Empty, 0, err
	}

	txID, err := s.hrpc.SubmitTx(ctx, txRaw)
	if err != nil {
		return ids.Empty, 0, err
	}

	return txID, entranceEpochNumber + 1, nil
}

func (s *SeqClient) Epoch() uint64 {
	s.epochNumberL.RLock()
	defer s.epochNumberL.RUnlock()

	return s.epochNumber
}

// func (s *SeqClient) GenerateSeqTxsFromEthRaws(ctx context.Context, ethTxs []hexutil.Bytes) ([]*chain.Transaction, error) {
// 	if len(s.Namespace) == 0 {
// 		return nil, fmt.Errorf("namespace not set yet")
// 	}

// 	parser := s.parser

// 	unitPrices, err := s.hrpc.UnitPrices(ctx, true)
// 	if err != nil {
// 		return nil, err
// 	}

// 	pubkey := s.signer.PublicKey()
// 	rsender := auth.NewED25519Address(pubkey)

// 	acts := make([]chain.Action, 0, len(ethTxs))
// 	for _, ethTx := range ethTxs {
// 		if len(ethTx) == 0 {
// 			return nil, fmt.Errorf("provided a empty eth tx")
// 		}
// 		action := actions.SequencerMsg{
// 			ChainID:     s.Namespace,
// 			Data:        ethTx,
// 			FromAddress: rsender,
// 			RelayerID:   0,
// 		}
// 		acts = append(acts, &action)
// 	}

// 	now := time.Now().UnixMilli()
// 	authFactory := auth.NewED25519Factory(s.signer)

// 	actionRegistry, authRegistry := parser.Registry()

// 	txs := make([]*chain.Transaction, 0, len(ethTxs))
// 	for _, act := range acts {
// 		maxUnits, _, err := chain.EstimateUnits(parser.Rules(now), []chain.Action{act}, authFactory)
// 		if err != nil {
// 			return nil, err
// 		}
// 		maxFee, err := fees.MulSum(unitPrices, maxUnits)
// 		if err != nil {
// 			return nil, err
// 		}
// 		base := &chain.Base{
// 			Timestamp: utils.UnixRMilli(now, parser.Rules(now).GetValidityWindow()),
// 			ChainID:   s.ChainID,
// 			MaxFee:    maxFee,
// 		}

// 		tx := chain.NewTx(base, []chain.Action{act})
// 		tx, err = tx.Sign(authFactory, actionRegistry, authRegistry)
// 		if err != nil {
// 			return nil, err
// 		}

// 		txs = append(txs, tx)
// 	}

// 	return txs, nil
// }

// func (s *SeqClient) GenerateTransferTx(ctx context.Context, to codec.Address, value uint64, memo []byte) (*chain.Transaction, error) {
// 	if len(s.Namespace) == 0 {
// 		return nil, fmt.Errorf("namespace not set yet")
// 	}

// 	parser := s.parser
// 	act := &actions.Transfer{
// 		To:    to,
// 		Value: value,
// 		Memo:  memo,
// 	}

// 	unitPrices, err := s.hrpc.UnitPrices(ctx, true)
// 	if err != nil {
// 		return nil, err
// 	}

// 	now := time.Now().UnixMilli()
// 	authFactory := auth.NewED25519Factory(s.signer)
// 	actionRegistry, authRegistry := parser.Registry()

// 	maxUnits, _, err := chain.EstimateUnits(parser.Rules(now), []chain.Action{act}, authFactory)
// 	if err != nil {
// 		return nil, err
// 	}
// 	maxFee, err := fees.MulSum(unitPrices, maxUnits)
// 	if err != nil {
// 		return nil, err
// 	}
// 	base := &chain.Base{
// 		Timestamp: utils.UnixRMilli(now, parser.Rules(now).GetValidityWindow()),
// 		ChainID:   s.ChainID,
// 		MaxFee:    maxFee,
// 	}
// 	tx := chain.NewTx(base, []chain.Action{act})
// 	tx, err = tx.Sign(authFactory, actionRegistry, authRegistry)
// 	if err != nil {
// 		return nil, err
// 	}
// 	return tx, nil

// }
