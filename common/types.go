package common

import (
	"github.com/AnomalyFi/hypersdk/codec"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ethereum/go-ethereum/common/hexutil"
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

const HEADER_ROLLUP_SIG = "X-ROLLUP-SEQ-SIG"

type GetPayloadRequest struct {
	ChainID     string `json:"chainId"`
	BlockNumber uint64 `json:"blockNumber"`
}

type GetPayloadResponse struct {
	// First TOB txs then ROB txs
	Transactions []hexutil.Bytes `json:"transactions"`
}
