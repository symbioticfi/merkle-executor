package transaction

import (
	"context"
	"encoding/json"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

type privateTransaction struct {
	Tx             string `json:"tx"`
	MaxBlockNumber string `json:"maxBlockNumber"`
	Preferences    struct {
		Fast bool `json:"fast"`
	} `json:"preferences"`
}

func (r *BundleRouter) privateSubmissions(raw string, lastBlock uint64) []func(context.Context) bool {
	protect := privateTransaction{Tx: raw, MaxBlockNumber: hexutil.EncodeUint64(lastBlock)}
	protect.Preferences.Fast = true
	return []func(context.Context) bool{
		func(ctx context.Context) bool {
			return r.sendPrivate(ctx, "https://relay.flashbots.net", "eth_sendPrivateTransaction", [1]privateTransaction{protect}, true)
		},
		func(ctx context.Context) bool {
			return r.sendPrivate(ctx, "https://rpc.mevblocker.io/fast", "eth_sendRawTransaction", [1]string{raw}, false)
		},
	}
}

func (r *BundleRouter) sendPrivate(ctx context.Context, endpoint, method string, params any, authenticate bool) bool {
	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		ID      int    `json:"id"`
		Params  any    `json:"params"`
	}{"2.0", method, 1, params})
	if err != nil {
		return false
	}
	var auth string
	if authenticate {
		auth, err = bundleAuthentication(body, r.key)
		if err != nil {
			return false
		}
	}
	// Raw routes get one submission. Only block-targeted bundles are retried.
	return r.post(ctx, endpoint, auth, body).acknowledged(false)
}
