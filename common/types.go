package common

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/AnomalyFi/hypersdk/chain"
	"github.com/AnomalyFi/hypersdk/codec"
	"github.com/AnomalyFi/nodekit-seq/actions"
	seqtypes "github.com/AnomalyFi/nodekit-seq/types"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/bits-and-blooms/bitset"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
)

type RollupRegistration struct {
	FeeReceipient   codec.Address `json:"feeRecipient"`
	SequencerPubkey []byte        `json:"sequencerPubkey"`
	Namespace       []byte        `json:"namespace"`
}

type RollupRegistrationResponse struct {
	TxID  ids.ID `json:"txID"`
	Epoch uint64 `json:"epoch"`
}

type RollupOptOut struct {
	Namespace []byte `json:"namespace"`
}

type RollupOptOutResponse struct {
	TxID  ids.ID `json:"txID"`
	Epoch uint64 `json:"epoch"`
}

const RollupSigHeader = "X-ROLLUP-SEQ-SIG"

type GetPayloadRequest struct {
	ChainID     string `json:"chainId"`
	BlockNumber uint64 `json:"blockNumber"`
}

type GetPayloadResponse struct {
	// First TOB txs then ROB txs
	Transactions []hexutil.Bytes `json:"transactions"`
}

const (
	RollupStatusUnknown = iota
	RollupManagedByNodeKit
	RollupNotManagedByNodeKit
)

type RollupStatusRequest struct {
	ChainID string `json:"chainID"`
	Height  uint64 `json:"height"`
}

type RollupStatusResponse struct {
	Status int `json:"status"`
}

type ArcadiaToSEQChunkMessage struct {
	ChunkID          ids.ID        `json:"chunkID"`
	Epoch            uint64        `json:"epoch"`
	BuilderSignature []byte        `json:"builderSignature"`
	Chunk            *ArcadiaChunk `json:"chunk"`
	RemovedBitSet    []byte        `json:"removedBitSet"`
}

func (msg *ArcadiaToSEQChunkMessage) Reconstruct(parser chain.Parser) error {
	// reconstruct remove bitset
	bitsetLength := 0
	if msg.Chunk.RoB != nil {
		bitsetLength = len(msg.Chunk.RoB.Txs)
	} else {
		bitsetLength = len(msg.Chunk.ToB.Bundles)
	}
	buf := bytes.NewBuffer(msg.RemovedBitSet)
	bs := bitset.New(uint(bitsetLength))
	if _, err := bs.ReadFrom(buf); err != nil {
		return fmt.Errorf("unable to parse remove bitset, raw: %+v, err: %s", msg.RemovedBitSet, err)
	}

	// reconstruct chunk
	return msg.Chunk.Reconstruct(parser, bs)
}

type ArcadiaChunk struct {
	ToB *ToBChunk `json:"tob"`
	RoB *RoBChunk `json:"rob"`

	ToBNonce uint64 `json:"tobnonce"`
	txs      map[string]ethtypes.Transactions
}

func (chunk *ArcadiaChunk) Txs() map[string]ethtypes.Transactions {
	return chunk.txs
}

func (chunk *ArcadiaChunk) Reconstruct(parser chain.Parser, bs *bitset.BitSet) error {
	isToB := chunk.ToB != nil
	if isToB {
		chunk.ToB.removedBitSet = bs
		if err := chunk.ToB.Reconstruct(parser); err != nil {
			return err
		}
		chunk.txs = chunk.ToB.txs
	} else {
		chunk.RoB.removedBitSet = bs
		if err := chunk.RoB.Reconstruct(parser); err != nil {
			return err
		}
		chunk.txs = map[string]ethtypes.Transactions{
			chunk.RoB.ChainID: chunk.RoB.txs,
		}
	}
	return nil
}

type ToBChunk struct {
	Bundles       []*CrossRollupBundle `json:"bundles"`
	txs           map[string]ethtypes.Transactions
	removedBitSet *bitset.BitSet
}

func (tob *ToBChunk) Reconstruct(parser chain.Parser) error {
	if tob.removedBitSet == nil || tob.removedBitSet.Len() != uint(len(tob.Bundles)) {
		return fmt.Errorf("removeBitSet not set or length of match, bitset length: %d, bundle length: %d", tob.removedBitSet.Len(), len(tob.Bundles))
	}
	txs := make(map[string]ethtypes.Transactions)
	for i, bundle := range tob.Bundles {
		if tob.removedBitSet.Test(uint(i)) {
			continue
		}

		if err := bundle.Initialize(parser); err != nil {
			return err
		}
		for domain, bundleTxs := range bundle.txs {
			l := txs[domain]
			l = append(l, bundleTxs...)
			txs[domain] = l
		}
	}

	tob.txs = txs
	return nil
}

type RoBChunk struct {
	ChainID     string   `json:"chain_id"`
	Txs         [][]byte `json:"txs"` // individually marshalled list of SEQ txs
	BlockNumber uint64   `json:"block_number"`

	// following fields will be populated after initialization
	removedBitSet *bitset.BitSet
	txs           ethtypes.Transactions
}

func (rob *RoBChunk) Reconstruct(parser chain.Parser) error {
	if rob.removedBitSet == nil || rob.removedBitSet.Len() != uint(len(rob.Txs)) {
		return fmt.Errorf("removeBitSet not set or length of match, bitset length: %d, bundle length: %d", rob.removedBitSet.Len(), len(rob.Txs))
	}
	txs := make(ethtypes.Transactions, 0, len(rob.Txs))
	actionReg, authReg := parser.Registry()
	for _, otx := range rob.Txs {
		_, seqTxs, err := chain.UnmarshalTxs(otx, 1, actionReg, authReg)
		if err != nil {
			return fmt.Errorf("unable to unmarshal tx: %s", err.Error())
		}
		if len(seqTxs) == 0 {
			return fmt.Errorf("detected zero or nil tx for rob chunk")
		}
		if len(seqTxs) != 1 {
			return fmt.Errorf("detected >1 tx for one ethTx for rob chunk")
		}
		seqTx := seqTxs[0]
		for _, action := range seqTx.Actions {
			msg, ok := action.(*actions.SequencerMsg)
			if !ok {
				return fmt.Errorf("unable to assert action to be SequencerMsg")
			}

			chainIDu64 := binary.LittleEndian.Uint64(msg.ChainID)
			chainID := big.NewInt(int64(chainIDu64))
			chainIDstr := hexutil.EncodeBig(chainID)
			if chainIDstr != rob.ChainID {
				return fmt.Errorf("wrong seq msg for chainID, have: %s, want: %s", chainIDstr, rob.ChainID)
			}

			tx := new(ethtypes.Transaction)
			err := tx.UnmarshalBinary(msg.Data)
			if err != nil {
				return err
			}

			txs = append(txs, tx)
		}
	}

	rob.txs = txs
	return nil
}

type CrossRollupBundle struct {
	// TODO: we may need to separate txs populated from javelin-rpc plugins from [Txs]
	// as [BundleHash] is calculated by the original txs
	BundleHash        string              `json:"bundleHash"`
	Txs               []byte              `json:"txs"` // a seq seqMsgTx
	RevertingTxHashes map[string]struct{} `json:"revertingTxHashes"`

	// following fields will be populated after initialization
	txs map[string]ethtypes.Transactions
}

func (bundle *CrossRollupBundle) Initialize(parser chain.Parser) error {
	actionReg, authReg := parser.Registry()

	txs := make(map[string]ethtypes.Transactions)
	_, seqTxs, err := chain.UnmarshalTxs(bundle.Txs, 1, actionReg, authReg)
	if err != nil {
		return err
	}

	if len(seqTxs) != 1 {
		return fmt.Errorf("detect >1 seqTx for a bundle")
	}

	seqTx := seqTxs[0]
	for _, action := range seqTx.Actions {
		msg, ok := action.(*actions.SequencerMsg)
		if !ok {
			return fmt.Errorf("failed to assert action to be SequencerMsg")
		}

		chainIDu64 := binary.LittleEndian.Uint64(msg.ChainID)
		chainID := big.NewInt(int64(chainIDu64))
		chainIDstr := hexutil.EncodeBig(chainID)

		tx := new(ethtypes.Transaction)
		err := tx.UnmarshalBinary(msg.Data)
		if err != nil {
			return err
		}

		l := txs[chainIDstr]
		l = append(l, tx)
		txs[chainIDstr] = l
	}

	bundle.txs = txs
	return nil
}

type RollupBlockCertInfo struct {
	RoBCert  *seqtypes.DACertInfo
	ToBCerts []*seqtypes.DACertInfo
}
