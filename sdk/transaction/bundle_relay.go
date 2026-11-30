package transaction

import (
	"crypto/ecdsa"
	"encoding/json"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
)

func rpcPayload(method string, params any) ([]byte, error) {
	return json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		ID      int    `json:"id"`
		Params  any    `json:"params"`
	}{"2.0", method, 1, params})
}

type relayBundle struct {
	Transactions         []string `json:"txs"`
	BlockNumber          string   `json:"blockNumber"`
	MinTimestamp         int64    `json:"minTimestamp,omitempty"`
	MaxTimestamp         int64    `json:"maxTimestamp,omitempty"`
	MaxBlockNumber       string   `json:"maxBlockNumber,omitempty"`
	Builders             []string `json:"builders,omitempty"`
	ReplacementUUID      string   `json:"replacementUuid,omitempty"`
	ReplacementNonce     uint64   `json:"replacementNonce,omitempty"`
	ReplacementSeqNumber uint64   `json:"replacementSeqNumber,omitempty"`
	Credit               *bool    `json:"credit,omitempty"`
}

func bundleAuthentication(body []byte, key *ecdsa.PrivateKey) (string, error) {
	if key == nil {
		return "", nil
	}
	hash := accounts.TextHash([]byte(crypto.Keccak256Hash(body).Hex()))
	signature, err := crypto.Sign(hash, key)
	if err != nil {
		return "", errors.Errorf("sign bundle RPC authentication: %w", err)
	}
	signature[64] += 27
	return crypto.PubkeyToAddress(key.PublicKey).Hex() + ":" + hexutil.Encode(signature), nil
}
