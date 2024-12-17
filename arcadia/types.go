package arcadia

import "github.com/ethereum/go-ethereum/common/hexutil"

type GetPayloadRequest struct {
	ChainID     string `json:"chainId"`
	BlockNumber uint64 `json:"blockNumber"`
}

type GetPayloadResponse struct {
	Transactions []hexutil.Bytes `json:"transactions"`
}
