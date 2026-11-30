package transaction

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
)

type bundlePhase uint64

const (
	bundlePreview  bundlePhase = 1
	bundleWithdraw bundlePhase = 2
	bundleFinal    bundlePhase = 3
)

type bundleSubmission struct {
	route   builderRoute
	payload relayBundle
}

// BundleRouter delivers signed bundles over independent builder routes and
// reuses connections. It starts network work only when called by a host.
type BundleRouter struct {
	chainID             uint64
	routes              []builderRoute
	client              *http.Client
	key                 *ecdsa.PrivateKey
	privateTransactions bool

	mu        sync.Mutex
	lastProbe time.Time
	samples   map[string][]routeSample
}

// NewBundleRouter uses the built-in Ethereum mainnet routes for a nil list.
// An explicit list replaces them, and an empty list disables bundle delivery.
// Known authenticated routes can use an ephemeral, separate signing identity.
func NewBundleRouter(chainID uint64, endpoints []string, authKeyHex string) (*BundleRouter, error) {
	routes := configuredBuilderRoutes(chainID, endpoints)
	if len(routes) == 0 {
		return nil, nil
	}
	for i, endpoint := range endpoints {
		u, err := url.ParseRequestURI(endpoint)
		if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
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
	} else if requiresBundleAuth(routes) {
		var err error
		key, err = crypto.GenerateKey()
		if err != nil {
			return nil, errors.Errorf("create bundle authentication identity: %w", err)
		}
	}
	return &BundleRouter{
		chainID: chainID, routes: routes, key: key, samples: make(map[string][]routeSample),
		privateTransactions: chainID == 1 && endpoints == nil,
		client:              &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func requiresBundleAuth(routes []builderRoute) bool {
	for _, route := range routes {
		if route.name != "" {
			return true
		}
	}
	return false
}

// Broadcast submits the same signed bytes to the routes that support the
// request's target. An acknowledgment is transport evidence only.
func (r *BundleRouter) Broadcast(ctx context.Context, txs []*types.Transaction, target BundleTarget) error {
	return r.broadcast(ctx, txs, target, false)
}

func (r *BundleRouter) broadcast(ctx context.Context, txs []*types.Transaction, target BundleTarget, private bool) error {
	raw, err := r.rawTransactions(txs)
	if err != nil {
		return err
	}
	bundles := r.submissions(raw, target, bundleFinal, [32]byte{}, 0)
	if private && r.privateTransactions && len(raw) == 1 && target.Earliest.IsZero() && target.BlockNumber+1 != 0 {
		return r.dispatch(ctx, target, bundles, false, r.privateSubmissions(raw[0], target.BlockNumber+1)...)
	}
	return r.dispatch(ctx, target, bundles, false)
}

func (r *BundleRouter) rawTransactions(txs []*types.Transaction) ([]string, error) {
	if len(txs) == 0 {
		return nil, errors.New("empty transaction bundle")
	}
	transactions := make([]string, len(txs))
	for i, tx := range txs {
		if tx == nil {
			return nil, errors.New("missing bundle transaction")
		}
		if r.chainID != 0 && (!tx.ChainId().IsUint64() || tx.ChainId().Uint64() != r.chainID) {
			return nil, errors.New("bundle transaction chain ID mismatch")
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			return nil, errors.Errorf("encode bundle transaction: %w", err)
		}
		transactions[i] = hexutil.Encode(raw)
	}
	return transactions, nil
}

func (r *BundleRouter) submissions(txs []string, target BundleTarget, phase bundlePhase, seed [32]byte, lastBlock uint64) []bundleSubmission {
	var submissions []bundleSubmission
	sequence := seed != [32]byte{}
	for _, route := range r.routes {
		if sequence && route.replacement == noReplacement {
			continue
		}
		if lastBlock != 0 && route.name != "debuilder" {
			continue
		}
		// Explicit time constraints require both bounds. A height-only API
		// cannot safely hold an exact-slot preview across a skipped slot.
		if !target.Earliest.IsZero() && route.timestamps != timestampBoth {
			continue
		}
		p := relayBundle{Transactions: txs, BlockNumber: hexutil.EncodeUint64(target.BlockNumber), Builders: route.builders}
		if route.timestamps == timestampBoth {
			p.MaxTimestamp = target.Latest.Unix()
		}
		if !target.Earliest.IsZero() {
			p.MinTimestamp = target.Earliest.Unix()
		}
		if route.name == "debuilder" {
			p.Credit = new(false)
			if lastBlock != 0 {
				p.MaxBlockNumber = hexutil.EncodeUint64(lastBlock)
			}
		}
		if sequence {
			p.ReplacementUUID = replacementUUID(seed, route.name)
			if route.replacement == replacementNonce {
				p.ReplacementNonce = uint64(phase)
			} else {
				p.ReplacementSeqNumber = uint64(phase)
			}
		}
		if phase == bundleWithdraw {
			if route.offSlot {
				p.MinTimestamp++
				p.MaxTimestamp++
			} else {
				p.Transactions = []string{}
			}
		}
		if sequence && phase != bundlePreview && len(route.endpoints) > 1 {
			// Later stages reach every ingress that could have received a preview.
			for _, endpoint := range route.endpoints {
				regional := route
				regional.endpoints = []string{endpoint}
				submissions = append(submissions, bundleSubmission{regional, p})
			}
			continue
		}
		submissions = append(submissions, bundleSubmission{route, p})
	}
	return submissions
}

func replacementUUID(seed [32]byte, venue string) string {
	hash := sha256.Sum256(append(seed[:], venue...))
	hash[6] = hash[6]&0x0f | 0x40
	hash[8] = hash[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", hash[:4], hash[4:6], hash[6:8], hash[8:10], hash[10:16])
}

func (r *BundleRouter) dispatch(ctx context.Context, target BundleTarget, submissions []bundleSubmission, requireAll bool, private ...func(context.Context) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if target.BlockNumber == 0 || target.Latest.IsZero() || target.Earliest.After(target.Latest) {
		return errors.New("invalid bundle target")
	}
	if len(submissions) == 0 {
		return errors.New("no builder supports the bundle target")
	}
	deadline := minTime(time.Now().Add(5*time.Second), target.Latest)
	if cutoff, ok := ctx.Deadline(); ok {
		deadline = minTime(deadline, cutoff)
	}
	if !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	count := len(submissions) + len(private)
	results := make(chan bool, count)
	start := func(attempt func(context.Context) bool) {
		go func() {
			send, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
			defer cancel()
			results <- attempt(send)
		}()
	}
	for _, submission := range submissions {
		start(func(ctx context.Context) bool { return r.sendToBuilder(ctx, submission) })
	}
	for _, attempt := range private {
		start(attempt)
	}
	missed := false
	for range count {
		select {
		case ok := <-results:
			if ok && !requireAll {
				return nil
			}
			missed = missed || !ok
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if requireAll && !missed {
		return nil
	}
	if requireAll {
		return errors.New("some builder acknowledgments were unavailable")
	}
	return errors.New("no bundle relay acknowledged the transaction")
}
