package server

import (
	"context"
	"fmt"

	"github.com/AnomalyFi/sidecar/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/sirupsen/logrus"
)

func (s *SidecarService) getPayloadFromDA(ctx context.Context, getPayloadReq *common.GetPayloadRequest, force bool) ([]hexutil.Bytes, error) {
	log := s.log.WithFields(logrus.Fields{
		"blockNumber": getPayloadReq.BlockNumber,
		"method":      "getPayloadFromDA",
	})

	rollupBlockCerts, err := s.seq.GetRollupBlockCerts(ctx, getPayloadReq.ChainID, getPayloadReq.BlockNumber, force)
	switch err {
	case common.ErrRoBNotSettled:
		log.WithError(err).Debug("rob is not settled on SEQ")
		return nil, err
	case common.ErrCurRoBCertNotExists:
		log.WithError(err).Debug("cert not yet uploaded to SEQ")
		return nil, err
	case nil:
		if rollupBlockCerts == nil {
			log.Debug("block related certs not found on SEQ, this block should be not managed by Nodekit")
			return nil, fmt.Errorf("cert is nil, not managed by NodeKit")
		}
	default:
		log.WithError(err).Debug("unable to fetch related certs")
		return nil, err
	}

	payloadTxs, err := s.da.GetPayloadByCerts(ctx, rollupBlockCerts)
	if err != nil {
		log.WithError(err).Debug("unable to fetch payload from DA by certs")
		return nil, err
	}

	return payloadTxs, nil
}
