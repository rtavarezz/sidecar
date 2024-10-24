package server

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/AnomalyFi/hypersdk/chain"
	"github.com/AnomalyFi/hypersdk/crypto/ed25519"
	"github.com/AnomalyFi/hypersdk/pubsub"
	hrpc "github.com/AnomalyFi/hypersdk/rpc"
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

	epochNumber uint64
	epochL      sync.Mutex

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

	client := SeqClient{
		srpc:   scli,
		hrpc:   hcli,
		wsCli:  wsCli,
		signer: signer,

		Namespace: nil,

		parser:        parser,
		ChainID:       chainID,
		NetworkID:     uint32(networkID),
		BuilderPubKey: nil,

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
				bctx, cancel := context.WithTimeout(ctx, 1*time.Second)
				blk, _, _, _, err := wsCli.ListenBlock(bctx, parser)
				cancel()
				if err != nil {
					log.Error("unable to listen block", "err", err)
					continue
				}

				client.blockHeadL.Lock()
				client.blockHead = blk
				client.blockHeadL.Unlock()

				if blk.Hght%6 == 0 {
					client.epochL.Lock()
					client.epochNumber += 1
					// TODO: getBuilder whenever a new epoch is triggered.
					// Check below and make sure this is correct.
					client.BuilderPubKey = client.GetBuilder()
					client.epochL.Unlock()
				}

				// query next proposer on receiving a new block, this save us time while we do compuating during round trip
				nextProposer, err := client.nextProposer(ctx)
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

// TODO this first version is only checking if we are exited for the current epoch but this needs to happen ahead of time instead.
func (s *SeqClient) IsExited() bool {
	ctx := context.Background()

	s.epochL.Lock()
	defer s.epochL.Unlock()
	currEpoch := s.CurrentEpoch()
	info, err := s.srpc.GetEpochExits(ctx, currEpoch)
	if err != nil {
		log.Error("unable to get epoch exits", "err", err)
		return false
	}
	for _, exit := range info.Exits {
		if bytes.Equal(exit.Namespace, s.Namespace) && currEpoch == exit.Epoch {
			return true
		}
	}

	return false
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

// TODO: needs height passed as arg in hypersdk func below
func (s *SeqClient) nextProposer(ctx context.Context) (*hrpc.NextProposerReply, error) {
	return s.hrpc.NextProposer(ctx, uint64(0))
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
