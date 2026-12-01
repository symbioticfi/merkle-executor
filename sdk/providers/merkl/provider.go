// Package merkl prepares cumulative Merkl rewards for an account self-claim.
package merkl

import (
	"context"
	"encoding/hex"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"

	multicall "github.com/symbioticfi/merkle-executor/sdk/bindings/multicall3"
	"github.com/symbioticfi/merkle-executor/sdk/parse"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	wire "github.com/symbioticfi/merkle-executor/sdk/protocoltypes"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

// Config is the direct typed carrier derived from an authenticated claim leaf.
type Config struct {
	HTTP            protocolio.HTTPConfig
	Multicall3      string
	Distributor     string
	Tokens          []string
	ProofCapacities []int
	Action          string
	CalldataBytes   int
	ClaimableInputs []uint
}

// The HTTP response owns the immutable reward rows for this preparation.
type rewardSet struct {
	rows  map[common.Address]*wire.MerklReward
	pairs []proofPair // Used serially by the preparation that owns this inventory.
}

func (set rewardSet) tokens() []string {
	tokens := make([]string, 0, len(set.rows))
	for token := range set.rows {
		tokens = append(tokens, token.Hex())
	}
	sort.Strings(tokens)
	return tokens
}

var errAbsentReward = errors.Errorf("%w: Merkl reward absent", provider.ErrNotReady)

func rewards(ctx context.Context, client *protocolio.Client, account common.Address, chainID *big.Int) (rewardSet, error) {
	var v []wire.MerklEntry
	_, e := client.JSON(ctx, http.MethodGet, "/v4/users/"+strings.ToLower(account.Hex())+"/rewards?chainId="+chainID.String(), nil, &v)
	if e != nil {
		return rewardSet{}, e
	}
	if v == nil {
		return rewardSet{}, errors.New("Merkl response must be a rewards array")
	}
	return indexRewards(v, chainID.Int64())
}

func indexRewards(entries []wire.MerklEntry, chainID int64) (rewardSet, error) {
	var selected rewardSet
	for _, entry := range entries {
		if entry.Chain.ID <= 0 || entry.Rewards == nil {
			return rewardSet{}, errors.New("Merkl malformed chain entry")
		}
		if entry.Chain.ID != chainID {
			continue
		}
		if selected.rows != nil {
			return rewardSet{}, errors.New("Merkl response contains duplicate chain entries")
		}
		selected.rows = make(map[common.Address]*wire.MerklReward, len(entry.Rewards))
		for i := range entry.Rewards {
			reward := &entry.Rewards[i]
			token, err := parse.Address(reward.Token.Address)
			if err != nil {
				return rewardSet{}, errors.New("Merkl malformed token address")
			}
			if _, duplicate := selected.rows[token]; duplicate {
				return rewardSet{}, errors.New("Merkl duplicate reward token")
			}
			selected.rows[token] = reward
		}
	}
	// Pending rewards have no finalized leaf and must stay out of claim selection.
	depth := 0
	for token, reward := range selected.rows {
		depth = max(depth, len(reward.Proofs))
		if reward.Amount != "0" || reward.Claimed != "0" || len(reward.Proofs) != 0 {
			continue
		}
		if _, err := parse.Uint256(reward.Pending); err == nil && reward.Token.Decimals >= 0 && reward.Token.Decimals <= 255 {
			delete(selected.rows, token)
		}
	}
	if len(selected.rows) > 1 && depth > 0 {
		selected.pairs = make([]proofPair, min(depth, 64))
	}
	return selected, nil
}

type Provider struct {
	cfg         Config
	deps        provider.Deps
	client      *protocolio.Client
	distributor common.Address
	multicall   common.Address
	tokens      []common.Address
}

// New consumes an immutable carrier derived from the authenticated claim leaf.
func New(c Config, deps provider.Deps) (*Provider, error) {
	if e := protocolio.Action(c.Action); e != nil {
		return nil, e
	}
	if len(c.Tokens) == 0 || len(c.Tokens) > 32 || len(c.ProofCapacities) != len(c.Tokens) {
		return nil, errors.New("Merkl requires 1..32 tokens and one proofCapacities entry per token")
	}
	if c.CalldataBytes < 4 || c.CalldataBytes > 131072 {
		return nil, errors.New("Merkl calldataBytes outside 4..131072")
	}
	if len(c.ClaimableInputs) != 0 && len(c.ClaimableInputs) != len(c.Tokens) {
		return nil, errors.New("Merkl input indexes must be empty or match tokens length")
	}
	seenInputs := map[uint]bool{}
	for _, i := range c.ClaimableInputs {
		if err := parse.InputIndex(i); err != nil {
			return nil, err
		}
		if seenInputs[i] {
			return nil, errors.New("Merkl duplicate input index")
		}
		seenInputs[i] = true
	}
	p := &Provider{cfg: c, deps: deps}
	var e error
	p.distributor, e = parse.Address(c.Distributor)
	if e != nil {
		return nil, e
	}
	p.multicall, e = parse.Address(c.Multicall3)
	if e != nil {
		return nil, errors.New("Merkl multicall3 must be a nonzero address")
	}
	seen := map[common.Address]bool{}
	for i, raw := range c.Tokens {
		t, e := parse.Address(raw)
		if e != nil {
			return nil, e
		}
		if seen[t] {
			return nil, errors.New("Merkl duplicate configured token")
		}
		seen[t] = true
		p.tokens = append(p.tokens, t)
		if c.ProofCapacities[i] < 0 || c.ProofCapacities[i] > 64 {
			return nil, errors.New("Merkl proof capacity outside 0..64")
		}
	}
	p.client, e = protocolio.NewHTTP(c.HTTP, deps.HTTP)
	if e != nil {
		return nil, e
	}
	if deps.Chain == nil {
		return nil, errors.New("Merkl chain reader required")
	}
	return p, nil
}

// Prepare serves one directly configured claim through the shared reward reads.
func (p *Provider) Prepare(ctx context.Context, s provider.Snapshot) (provider.Output, error) {
	if e := protocolio.Snapshot(s); e != nil {
		return provider.Output{}, e
	}
	if !s.ChainID.IsInt64() {
		return provider.Output{}, errors.New("Merkl API chain ID exceeds int64")
	}
	entries, e := rewards(ctx, p.client, s.Account, s.ChainID)
	if e != nil {
		return provider.Output{}, e
	}
	reads := newRewardReads(ctx, p.deps, s, nil, nil)
	out, claimable, e := p.prepareRewards(s, entries, func() ([]multicall.Multicall3Result, error) { return reads.forProvider(p) })
	if e == nil && claimable.Sign() == 0 {
		// Idle members are reported only after the whole claim validates.
		return provider.Output{}, errors.Errorf("%w: no unclaimed Merkl rewards", provider.ErrNotReady)
	}
	return out, e
}

// prepareRewards returns the claim and its total cumulative-minus-claimed delta.
func (p *Provider) prepareRewards(s provider.Snapshot, selected rewardSet, read func() ([]multicall.Multicall3Result, error)) (provider.Output, *big.Int, error) {
	for _, token := range p.tokens {
		if _, ok := selected.rows[token]; !ok {
			return provider.Output{}, nil, errAbsentReward
		}
	}
	results, e := read()
	if e != nil {
		return provider.Output{}, nil, e
	}
	if len(results) != 2+2*len(p.tokens) {
		return provider.Output{}, nil, errors.New("Merkl aggregate result count mismatch")
	}
	rawRoot := results[0].ReturnData
	if !getterWords(rawRoot, 1) {
		return provider.Output{}, nil, errors.New("invalid Merkl effective root response")
	}
	root := common.Hash(rawRoot[:32])
	if root == (common.Hash{}) {
		return provider.Output{}, nil, errors.New("Merkl effective root is empty")
	}
	claim, e := newClaimBuffer(s.Account, p.tokens, p.cfg.ProofCapacities, p.cfg.CalldataBytes)
	if e != nil {
		return provider.Output{}, nil, e
	}
	inputs := map[uint]string{}
	var defaultRecipient common.Address
	defaultLoaded := false
	claimable := new(big.Int)
	for i, t := range p.tokens {
		reward := selected.rows[t]
		amount, e := parse.Uint256(reward.Amount)
		if e != nil || amount.BitLen() > 208 {
			return provider.Output{}, nil, errors.New("Merkl cumulative amount exceeds distributor uint208")
		}
		apiClaimed, e := parse.Uint256(reward.Claimed)
		if e != nil || apiClaimed.Cmp(amount) > 0 {
			return provider.Output{}, nil, errors.New("Merkl invalid claimed amount")
		}
		if _, e = parse.Uint256(reward.Pending); e != nil {
			return provider.Output{}, nil, errors.New("Merkl invalid pending amount")
		}
		if reward.Token.Decimals < 0 || reward.Token.Decimals > 255 {
			return provider.Output{}, nil, errors.New("Merkl invalid token decimals")
		}
		if len(reward.Proofs) > p.cfg.ProofCapacities[i] {
			return provider.Output{}, nil, errors.New("Merkl proof does not fit approved proofCapacities layout")
		}
		proof := claim.fill(i, amount, len(reward.Proofs))
		if e := fillVerifiedProof(s.Account, t, amount, reward.Proofs, proof, root, selected.pairs); e != nil {
			return provider.Output{}, nil, e
		}
		rawClaimed := results[2+2*i].ReturnData
		if !getterWords(rawClaimed, 3) {
			return provider.Output{}, nil, errors.New("invalid Merkl claimed amount response")
		}
		var claimed big.Int
		if [32]byte(rawClaimed[:32]) != [32]byte{} {
			claimed.SetBytes(rawClaimed[:32])
		}
		if claimed.Cmp(amount) > 0 {
			return provider.Output{}, nil, errors.New("Merkl response older than on-chain claimed amount")
		}
		// The cumulative amount is already in the immutable claim payload.
		delta := amount.Sub(amount, &claimed)
		recipient, e := getterRecipient(results[3+2*i].ReturnData)
		if e != nil {
			return provider.Output{}, nil, errors.New("invalid Merkl claim recipient response")
		}
		if recipient == (common.Address{}) {
			if !defaultLoaded {
				defaultRecipient, e = getterRecipient(results[1].ReturnData)
				if e != nil {
					return provider.Output{}, nil, errors.New("invalid Merkl default claim recipient response")
				}
				defaultLoaded = true
			}
			recipient = defaultRecipient
		}
		if recipient != (common.Address{}) && recipient != s.Account {
			return provider.Output{}, nil, errors.New("Merkl distributor would redirect rewards away from account")
		}
		claimable.Add(claimable, delta)
		if len(p.cfg.ClaimableInputs) > 0 {
			inputs[p.cfg.ClaimableInputs[i]] = delta.String()
		}
	}
	// All three fields are hexadecimal or decimal ASCII, including when the
	// sum of multiple claim deltas exceeds uint256.
	data := make([]byte, 0, 128)
	data = append(data, `{"claimable":"`...)
	data = claimable.Append(data, 10)
	data = append(data, `","root":"0x`...)
	data = hex.AppendEncode(data, root[:])
	data = append(data, `","tokens":"`...)
	data = strconv.AppendInt(data, int64(len(p.tokens)), 10)
	data = append(data, '"', '}')
	return provider.Output{Inputs: inputs, Actions: map[string]hexutil.Bytes{p.cfg.Action: claim.data}, Data: data}, claimable, nil
}
