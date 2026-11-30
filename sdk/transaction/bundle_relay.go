package transaction

import (
	"crypto/ecdsa"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
)

// NewBundleBroadcaster configures the standard eth_sendBundle RPC. The optional
// Flashbots authentication identity is separate from the transaction signer.
func NewBundleBroadcaster(endpoints []string, authKeyHex string) (BundleBroadcaster, error) {
	send, err := NewBundleGroupBroadcaster(endpoints, authKeyHex)
	return send.Single(), err
}

// NewBundleGroupBroadcaster fans out an ordered group to configured eth_sendBundle relays.
func NewBundleGroupBroadcaster(endpoints []string, authKeyHex string) (BundleGroupBroadcaster, error) {
	router, err := NewBundleRouter(0, endpoints, authKeyHex)
	if router == nil || err != nil {
		return nil, err
	}
	return router.Broadcast, nil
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
