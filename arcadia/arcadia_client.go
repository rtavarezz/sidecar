package arcadia

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/sirupsen/logrus"
)

const (
	pathRegisterRollupRegister = "/arcadia/v1/rollup/register"
	pathRegisterRollupExit     = "/arcadia/v1/rollup/exit"
	pathGetPayload             = "/arcadia/v1/rollup/payload"
)

type IArcadiaClient interface {
	RegisterRollup(rollup *RegisterRollup) (bool, error)
	OptoutRollup(rollup *RegisterRollup) (bool, error)
	GetPayload(payloadReq *GetPayloadRequest) (*GetPayloadResponse, error)
}

var _ IArcadiaClient = (*ArcadiaClient)(nil)

type ArcadiaClient struct {
	URL    string
	logger *logrus.Entry
}

func NewArcadiaClient(logger *logrus.Entry, url string) (*ArcadiaClient, error) {
	return &ArcadiaClient{
		URL:    url,
		logger: logger,
	}, nil
}

func (ac *ArcadiaClient) RegisterRollup(rollup *RegisterRollup) (bool, error) {
	endpoint, err := url.JoinPath(ac.URL, pathRegisterRollupRegister)
	if err != nil {
		return false, err
	}

	// Convert payload to JSON
	jsonData, err := json.Marshal(rollup)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to marshal rollup info")
		return false, err
	}

	// Create a new HTTP POST request
	req, err := http.NewRequest("POST", endpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		ac.logger.WithError(err).Warn("unable to create http request")
		return false, err
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")

	// Execute the request
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to make http request")
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respPayload := make([]byte, 0)
		_, err := resp.Body.Read(respPayload)
		if err != nil {
			return false, fmt.Errorf("unable to register rollup: %s", err.Error())
		}
		return false, fmt.Errorf("unable to register rollup: %s", string(respPayload))
	}

	return true, nil
}

func (ac *ArcadiaClient) OptoutRollup(rollup *RegisterRollup) (bool, error) {
	endpoint, err := url.JoinPath(ac.URL, pathRegisterRollupExit)
	if err != nil {
		return false, err
	}

	// Convert payload to JSON
	jsonData, err := json.Marshal(rollup)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to marshal rollup info")
		return false, err
	}

	// Create a new HTTP POST request
	req, err := http.NewRequest("POST", endpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		ac.logger.WithError(err).Warn("unable to create http request")
		return false, err
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")

	// Execute the request
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to make http request")
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respPayload := make([]byte, 0)
		_, err := resp.Body.Read(respPayload)
		if err != nil {
			return false, fmt.Errorf("unable to register rollup: %s", err.Error())
		}
		return false, fmt.Errorf("unable to register rollup: %s", string(respPayload))
	}

	return true, nil
}

func (ac *ArcadiaClient) GetPayload(payloadReq *GetPayloadRequest) (*GetPayloadResponse, error) {
	endpoint, err := url.JoinPath(ac.URL, pathRegisterRollupExit)
	if err != nil {
		return nil, err
	}

	// Convert payload to JSON
	jsonData, err := json.Marshal(payloadReq)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to marshal rollup info")
		return nil, err
	}

	// Create a new HTTP POST request
	req, err := http.NewRequest("POST", endpoint, bytes.NewBuffer(jsonData))
	if err != nil {
		ac.logger.WithError(err).Warn("unable to create http request")
		return nil, err
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")

	// Execute the request
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		ac.logger.WithError(err).Warn("unable to make http request")
		return nil, err
	}
	defer resp.Body.Close()

	respPayload := make([]byte, 0)
	if _, err := resp.Body.Read(respPayload); err != nil {
		ac.logger.WithError(err).Warn("unable to read payload from response body")
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		if err != nil {
			return nil, fmt.Errorf("unable to register rollup: %s", err.Error())
		}
		return nil, fmt.Errorf("unable to register rollup: %s", string(respPayload))
	}

	payloadResp := new(GetPayloadResponse)
	if err := json.Unmarshal(respPayload, payloadResp); err != nil {
		return nil, fmt.Errorf("unable to unmarshal payload response: %s", err.Error())
	}

	return payloadResp, nil
}
