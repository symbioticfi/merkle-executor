package transaction

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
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
	if len(endpoints) == 0 {
		return nil, nil
	}
	for i, endpoint := range endpoints {
		u, err := url.ParseRequestURI(endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, errors.Errorf("invalid bundle relay URL at index %d", i)
		}
	}
	var key *ecdsa.PrivateKey
	if authKeyHex != "" {
		var err error
		key, err = crypto.HexToECDSA(strings.TrimPrefix(authKeyHex, "0x"))
		if err != nil {
			return nil, errors.New("invalid bundle authentication key")
		}
	}
	endpoints = slices.Clone(endpoints)
	// A signed transaction and authentication header must never follow a redirect.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, txs []*types.Transaction, target BundleTarget) error {
		return broadcastBundle(ctx, client, endpoints, key, txs, target)
	}, nil
}

type relayBundle struct {
	Transactions []string `json:"txs"`
	BlockNumber  string   `json:"blockNumber"`
	MinTimestamp int64    `json:"minTimestamp,omitempty"`
	MaxTimestamp int64    `json:"maxTimestamp"`
}

func broadcastBundle(ctx context.Context, client *http.Client, endpoints []string, key *ecdsa.PrivateKey, txs []*types.Transaction, target BundleTarget) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := minTime(time.Now().Add(5*time.Second), target.Latest)
	if cutoff, ok := ctx.Deadline(); ok {
		deadline = minTime(deadline, cutoff)
	}
	if !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	if len(txs) == 0 {
		return errors.New("empty transaction bundle")
	}
	transactions := make([]string, len(txs))
	for i, tx := range txs {
		if tx == nil {
			return errors.New("missing bundle transaction")
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			return errors.Errorf("encode bundle transaction: %w", err)
		}
		transactions[i] = hexutil.Encode(raw)
	}
	bundle := relayBundle{
		Transactions: transactions, BlockNumber: hexutil.EncodeUint64(target.BlockNumber),
		MaxTimestamp: target.Latest.Unix(),
	}
	if !target.Earliest.IsZero() {
		bundle.MinTimestamp = target.Earliest.Unix()
	}
	body, err := json.Marshal(struct {
		JSONRPC string         `json:"jsonrpc"`
		Method  string         `json:"method"`
		ID      int            `json:"id"`
		Params  [1]relayBundle `json:"params"`
	}{"2.0", "eth_sendBundle", 1, [1]relayBundle{bundle}})
	if err != nil {
		return errors.Errorf("encode bundle RPC request: %w", err)
	}
	auth, err := bundleAuthentication(body, key)
	if err != nil {
		return err
	}
	results := make(chan bool, len(endpoints))
	for _, endpoint := range endpoints {
		go func() {
			// The first acknowledgment can release the caller while other
			// relays still have until the original cutoff to receive the bytes.
			send, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
			defer cancel()
			results <- postBundle(send, client, endpoint, auth, body)
		}()
	}
	for range endpoints {
		select {
		case ok := <-results:
			if ok {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.New("no bundle relay acknowledged the transaction")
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

func postBundle(ctx context.Context, client *http.Client, endpoint, auth string, body []byte) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("X-Flashbots-Signature", auth)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if resp.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&response) != nil ||
		(len(response.Error) != 0 && !bytes.Equal(response.Error, []byte("null"))) {
		return false
	}
	var hash common.Hash
	if json.Unmarshal(response.Result, &hash) == nil {
		return hash != (common.Hash{})
	}
	var acknowledgment struct {
		BundleHash common.Hash `json:"bundleHash"`
	}
	return json.Unmarshal(response.Result, &acknowledgment) == nil && acknowledgment.BundleHash != (common.Hash{})
}
