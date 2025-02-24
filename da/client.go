package da

import (
	"context"
	"encoding/json"

	"github.com/AnomalyFi/hypersdk/chain"
	"github.com/AnomalyFi/sidecar/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/rollkit/go-da"
	"github.com/sirupsen/logrus"
)

type DACertificate = []byte

type BlobInfo struct {
	BlobID      []DACertificate
	Proof       []da.Proof
	IsFinalized bool
}

type IDAClient interface {
	GetPayloadByCerts(ctx context.Context, certInfo *common.RollupBlockCertInfo) ([]hexutil.Bytes, error)
}

var _ IDAClient = (*DAClient)(nil)

type DAClientConfig struct {
	DA        da.DA
	SEQParser chain.Parser
	Logger    *logrus.Entry

	RollupChainID string
	BlobNamespace []byte
}

type DAClient struct {
	logger *logrus.Entry

	cli       da.DA
	seqParser chain.Parser

	rollupChainID string
	blobNamespace []byte
}

func NewDAClient(cfg *DAClientConfig) (*DAClient, error) {
	return &DAClient{
		logger: cfg.Logger,

		cli:       cfg.DA,
		seqParser: cfg.SEQParser,

		rollupChainID: cfg.RollupChainID,
		blobNamespace: cfg.BlobNamespace,
	}, nil
}

func (da *DAClient) GetPayloadByCerts(ctx context.Context, certInfo *common.RollupBlockCertInfo) ([]hexutil.Bytes, error) {
	ret := make([]hexutil.Bytes, 0)
	blobIDs := make([][]byte, 0, len(certInfo.ToBCerts)+1)
	// put ToB txs blob in the front
	for _, cert := range certInfo.ToBCerts {
		if cert.IsPlaceHolder {
			continue
		}

		blobInfo := new(BlobInfo)
		if err := json.Unmarshal(cert.Cert, blobInfo); err != nil {
			return nil, err
		}
		blobIDs = append(blobIDs, blobInfo.BlobID...)
	}

	// RoB blob at the tail
	if certInfo.RoBCert != nil && !certInfo.RoBCert.IsPlaceHolder {
		blobInfo := new(BlobInfo)
		if err := json.Unmarshal(certInfo.RoBCert.Cert, blobInfo); err != nil {
			return nil, err
		}
		blobIDs = append(blobIDs, blobInfo.BlobID...)
	}

	if len(blobIDs) != 0 {
		rawChunkMsgs, err := da.cli.Get(ctx, blobIDs, da.blobNamespace)
		if err != nil {
			return nil, err
		}
		for _, rawMsg := range rawChunkMsgs {
			chunkMsg := new(common.ArcadiaToSEQChunkMessage)
			if err := json.Unmarshal(rawMsg, chunkMsg); err != nil {
				return nil, err
			}
			if err := chunkMsg.Reconstruct(da.seqParser); err != nil {
				return nil, err
			}

			chunkTxs := chunkMsg.Chunk.Txs()
			if txs, ok := chunkTxs[da.rollupChainID]; ok {
				for _, tx := range txs {
					otx, err := tx.MarshalBinary()
					if err != nil {
						return nil, err
					}
					ret = append(ret, otx)
				}
			}
		}
	}
	return ret, nil
}
