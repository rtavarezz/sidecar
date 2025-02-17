package da

import (
	"github.com/rollkit/go-da"
	"github.com/rollkit/go-da/proxy"
)

type CelestiaConfig struct {
	// json.marshal and unmarshal use base64 standard scheme
	NamespaceID []byte `json:"namespaceID"`
	// 0.1 for arabica, 0.002 for mocha, should be dynamically updated from 3rd party service
	GasPrice    float64 `json:"gasPrice"`
	RPCAddr     string  `json:"rpcAddr"`
	AccessToken string  `json:"accessToken"`
}

func NewCelestiaDA(cfg *CelestiaConfig) (da.DA, error) {
	return proxy.NewClient(cfg.RPCAddr, cfg.AccessToken)
}
