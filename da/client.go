package da

import (
	"github.com/AnomalyFi/sidecar/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

type IDAClient interface {
	GetPayloadByCerts(*common.RollupBlockCertInfo) ([]hexutil.Bytes, error)
}

type DAClient struct {
}
