package arcadia

import "github.com/ethereum/go-ethereum/common/hexutil"

// RegisterRollup struct is used at both registeration & opt-out
type RegisterRollup struct {
	Namespace       []byte `json:"namespace" db:"namespace"`
	SequencerPubkey []byte `json:"sequencer_pubkey" db:"sequencer_pubkey"`
	Epoch           uint64 `json:"epoch" db:"epoch"`
}

type GetPayloadRequest struct {
	ChainID     string `json:"chainId"`
	BlockNumber uint64 `json:"blockNumber"`
}

type GetPayloadResponse struct {
	Transactions []hexutil.Bytes `json:"transactions"`
}
