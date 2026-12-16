package claims

import (
	"bytes"
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/infinifi"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

var (
	infiniFiABI       = infinifi.NewInfiniFi()
	infiniFiGateway   = common.HexToAddress("0x3f04b65Ddbd87f9CE0A2e7Eb24d80e7fb87625b5")
	lockingController = common.HexToAddress("0x1d95cC100D6Cd9C7BbDbD7Cb328d99b3D6037fF7")
	unwindingModule   = common.HexToAddress("0x7092A43aE5407666C78dBEA657a1891f42b3dFcc")
	redeemController  = common.HexToAddress("0xCb1747E89a43DEdcF4A2b831a0D94859EFeC7601")
)

func matchInfiniFi(s provider.Snapshot, a recipes.ManagedAction) (candidate, bool, error) {
	if s.ChainID == nil || s.ChainID.Cmp(big.NewInt(1)) != 0 || s.Account == (common.Address{}) {
		return candidate{}, false, nil
	}
	data := a.Leaf.Data
	c := candidate{Key: a.Key, Target: a.Leaf.Target, Data: data, Mask: a.Leaf.DataMask}
	switch {
	case bytes.Equal(data[:4], infiniFiABI.PackWithdraw(new(big.Int))[:4]):
		if len(data) != 36 {
			return candidate{}, false, errors.New("InfiniFi withdraw requires one timestamp")
		}
		c.method = "infiniFiWithdraw"
	case bytes.Equal(data[:4], infiniFiABI.PackClaimRedemption()):
		if len(data) != 4 {
			return candidate{}, false, errors.New("InfiniFi claimRedemption takes no arguments")
		}
		c.method = "claimRedemption"
	default:
		return candidate{}, false, nil
	}
	if err := a.Pinned(0, 4); err != nil {
		return candidate{}, false, err
	}
	return c, true, nil
}

// The gateway is upgradeable. Fail closed if it no longer routes the claim to
// the controller whose state we read (the locking controller's module is immutable).
func (p *Provider) checkController(ctx context.Context, s provider.Snapshot, name string, want common.Address) error {
	raw, err := protocolio.CallData(ctx, p.chain, s, infiniFiGateway, infiniFiABI.PackGetAddress(name))
	if err != nil {
		return err
	}
	got, err := infiniFiABI.UnpackGetAddress(raw)
	if err != nil || got != want {
		return errors.Errorf("unexpected InfiniFi %s", name)
	}
	return nil
}

func (p *Provider) infiniFiRedemption(ctx context.Context, s provider.Snapshot) ([]*big.Int, bool, error) {
	if err := p.checkController(ctx, s, "redeemController", redeemController); err != nil {
		return nil, false, err
	}
	raw, err := protocolio.CallData(ctx, p.chain, s, redeemController, infiniFiABI.PackUserPendingClaims(s.Account))
	if err != nil {
		return nil, false, err
	}
	// Funded USDC, including partial funding. Queued iUSD is not claimable.
	amount, err := infiniFiABI.UnpackUserPendingClaims(raw)
	if err != nil {
		return nil, false, errors.Errorf("decode InfiniFi pending claims: %w", err)
	}
	return nil, amount.Sign() > 0, nil
}

// EpochLib uses weeks starting three days after the Unix epoch.
const epochOffset = 3 * 86400

func infiniFiEpoch(timestamp uint64) uint64 { return (timestamp - epochOffset) / (7 * 86400) }

// Stop only on a callable page. A page of immature, slashed, masked-out or
// reverting withdrawals must not hide a later eligible timestamp.
func (p *Provider) infiniFiWithdrawals(ctx context.Context, s provider.Snapshot, c candidate) ([]provider.Output, error) {
	var outputs []provider.Output
	checked := false
	err := p.infinifi.visitUnwinds(ctx, s, func(rows []unwind) (bool, error) {
		if !checked {
			if err := p.checkController(ctx, s, "lockingController", lockingController); err != nil {
				return false, err
			}
			checked = true
		}
		ids, err := p.matureUnwinds(ctx, s, rows)
		if err != nil {
			return false, err
		}
		outputs, err = p.callableClaims(ctx, s, c, ids)
		return len(outputs) != 0, err
	})
	if err != nil {
		return nil, err
	}
	if len(outputs) == 0 {
		return nil, errors.Errorf("%w: no callable InfiniFi withdrawals", provider.ErrNotReady)
	}
	return outputs, nil
}

func (p *Provider) matureUnwinds(ctx context.Context, s provider.Snapshot, rows []unwind) ([]*big.Int, error) {
	requests := make([]protocolio.ReadRequest, len(rows))
	for i, row := range rows {
		timestamp := new(big.Int).SetUint64(row.timestamp)
		id := crypto.Keccak256Hash(protocolio.AddressWord(s.Account), protocolio.Word(timestamp))
		requests[i] = protocolio.ContractRead(unwindingModule, infiniFiABI.PackPositions(id), s.BlockNumber, true)
	}
	positions, err := protocolio.ReadGroup(ctx, p.chain, requests...)
	if err != nil {
		return nil, err
	}
	var mature []*big.Int
	requests = nil
	for i, row := range rows {
		raw, err := positions.At(i).CallData()
		if err != nil {
			return nil, err
		}
		pos, err := infiniFiABI.UnpackPositions(raw)
		if err != nil || uint64(pos.FromEpoch) != infiniFiEpoch(row.timestamp)+1 ||
			pos.ToEpoch <= pos.FromEpoch || pos.ToEpoch-pos.FromEpoch != row.epochs {
			return nil, errors.New("invalid InfiniFi unwind position at pinned block")
		}
		switch row.epochs {
		case 1, 2, 4, 6, 8, 13:
		default:
			continue
		}
		if uint64(pos.ToEpoch) <= infiniFiEpoch(s.Timestamp) {
			timestamp := new(big.Int).SetUint64(row.timestamp)
			mature = append(mature, timestamp)
			requests = append(requests, protocolio.ContractRead(unwindingModule, infiniFiABI.PackBalanceOf(s.Account, timestamp), s.BlockNumber, true))
		}
	}
	balances, err := protocolio.ReadGroup(ctx, p.chain, requests...)
	if err != nil {
		return nil, err
	}
	var ready []*big.Int
	for i, timestamp := range mature {
		raw, err := balances.At(i).CallData()
		if err != nil {
			return nil, err
		}
		// Shares at request time do not account for subsequent rewards and losses.
		amount, err := infiniFiABI.UnpackBalanceOf(raw)
		if err != nil {
			return nil, errors.Errorf("decode InfiniFi unwind balance: %w", err)
		}
		if amount.Sign() > 0 {
			ready = append(ready, timestamp)
		}
	}
	return ready, nil
}
