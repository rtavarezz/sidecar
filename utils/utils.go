package utils

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/core/types"
)

type ContextKey string

var (
	SignatureContextKey ContextKey = "signature"
)

func ValidateRawTx(rawTxBytes []byte) (bool, *types.Transaction, error) {
	// 2. Unmarshal into a types.Transaction
	var tx types.Transaction
	if err := tx.UnmarshalBinary(rawTxBytes); err != nil {
		return false, nil, err
	}

	// 3. Figure out the right signer. If the transaction has EIP-155 chain ID,
	//    it will appear in tx.ChainId(). Otherwise, fallback to the HomesteadSigner.
	signer := types.NewEIP155Signer(tx.ChainId())
	if tx.Type() != types.LegacyTxType && tx.ChainId() == nil {
		// For typed transactions (EIP-2930, EIP-1559), if chainId == nil, you may need
		// a fallback. But typically, go-ethereum sets chainId automatically.
		return false, nil, fmt.Errorf("typed transaction missing chain ID")
	}

	_, err := types.Sender(types.LatestSignerForChainID(signer.ChainID()), &tx)
	if err != nil {
		return false, nil, err
	}

	// TODO: some signature verification may needed
	return true, &tx, err
}

// GetSignatureFromContext retrieves the signature (as string) from the context.
// It returns the signature and true if present, or nil and false if not.
func GetSignatureFromContext(ctx context.Context) (string, bool) {
	sig, ok := ctx.Value(SignatureContextKey).(string)
	return sig, ok
}
