package da

import (
	"fmt"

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

const LegacyNamespaceIDMaxLen = 10

// ConstructCelestiaNamespace constructs a namespace from a namespace ID
// See: https://github.com/celestiaorg/celestia-app/blob/main/docs/architecture/adr-014-versioned-namespaces.md
// Namespace is constructed by Version | NamespaceID
// where Version occupies 1 byte and NamespaceID occupies 28bytes
func ConstructCelestiaNamespace(namespaceID []byte) ([]byte, error) {
	if len(namespaceID) > LegacyNamespaceIDMaxLen {
		return nil, fmt.Errorf("legacy namespace id greater than 10 bytes")
	}
	namespace := make([]byte, 29)
	// for version 0, the tail 10 bytes are user specifiable
	namespace[0] = 0
	copy(namespace[19:], namespaceID)
	return namespace, nil
}
