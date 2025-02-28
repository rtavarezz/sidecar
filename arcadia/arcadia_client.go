package arcadia

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/AnomalyFi/sidecar/common"
	"github.com/AnomalyFi/sidecar/utils"
	"github.com/sirupsen/logrus"
)

const (
	pathRegisterRollupRegister = "/arcadia/v1/rollup/register"
	pathRegisterRollupExit     = "/arcadia/v1/rollup/exit"
	pathGetPayload             = "/arcadia/v1/rollup/payload"
	pathReady                  = "/readyz"
)

type IArcadiaClient interface {
	GetPayload(payloadReq *GetPayloadRequest, sig string) (*GetPayloadResponse, error)
	Ping() error
}

var _ IArcadiaClient = (*ArcadiaClient)(nil)

type ArcadiaClient struct {
	URL    string
	logger *logrus.Entry
}

func NewArcadiaClient(logger *logrus.Entry, url string) (*ArcadiaClient, error) {
	apiURL := url + "/api"

	return &ArcadiaClient{
		URL:    apiURL,
		logger: logger,
	}, nil
}

func (ac *ArcadiaClient) Ping() error {
	endpoint, err := url.JoinPath(ac.URL, pathReady)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to make http request")
		return err
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("arcadia not not ready")
	}

	return nil
}

func (ac *ArcadiaClient) GetPayload(payloadReq *GetPayloadRequest, sig string) (*GetPayloadResponse, error) {
	endpoint, err := url.JoinPath(ac.URL, pathGetPayload)
	if err != nil {
		return nil, err
	}

	ac.logger.WithFields(logrus.Fields{
		"endpoint": endpoint,
		"req":      payloadReq,
	}).Debug("calling GetPayload of Arcadia")

	// Convert payload to JSON
	jsonData, err := json.Marshal(payloadReq)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to marshal rollup info")
		return nil, err
	}

	// Create a new HTTP POST request
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		ac.logger.WithError(err).Warn("unable to create http request")
		return nil, err
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(common.RollupSigHeader, sig)

	// Execute the request
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to make http request")
		return nil, err
	}
	defer resp.Body.Close()

	respPayload, err := io.ReadAll(resp.Body)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to read payload from response body")
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unable to get payload: %s", string(respPayload))
	}

	payloadResp := new(GetPayloadResponse)
	if err := json.Unmarshal(respPayload, payloadResp); err != nil {
		ac.logger.WithField("payloadResp", string(respPayload)).Debug("response payload")
		return nil, fmt.Errorf("unable to unmarshal payload response: %s", err.Error())
	}

	for _, otx := range payloadResp.Transactions {
		valid, tx, err := utils.ValidateRawTx(otx)
		if err != nil {
			return nil, err
		}
		if !valid {
			return nil, fmt.Errorf("transcation not valid, txHash: %s", tx.Hash().Hex())
		}
	}

	return payloadResp, nil
}
