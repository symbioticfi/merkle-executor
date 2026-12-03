package claims

import (
	"context"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

const mellowTimestampOffset = 100 // Receiver, array offset and array length precede the sole timestamp.

var mellowABI = func() abi.ABI {
	parsed, err := abi.JSON(strings.NewReader(`[
		{"type":"function","name":"claim","inputs":[{"name":"receiver","type":"address"},{"name":"timestamps","type":"uint32[]"}],"outputs":[{"name":"assets","type":"uint256"}]},
		{"type":"function","name":"requestsOf","inputs":[{"name":"account","type":"address"},{"name":"offset","type":"uint256"},{"name":"limit","type":"uint256"}],"outputs":[{"name":"requests","type":"tuple[]","components":[{"name":"timestamp","type":"uint256"},{"name":"shares","type":"uint256"},{"name":"isClaimable","type":"bool"},{"name":"assets","type":"uint256"}]}]}
	]`))
	if err != nil {
		panic(err)
	}
	return parsed
}()

type mellowRequest struct {
	Timestamp, Shares *big.Int
	IsClaimable       bool
	Assets            *big.Int
}

func (p *Provider) mellow(ctx context.Context, s provider.Snapshot, c candidate) ([]*big.Int, bool, error) {
	if c.args[0].(common.Address) != s.Account {
		return nil, false, errors.New("claim recipient is not the account")
	}
	const pageSize, maxPages = 16, 256
	var ready []*big.Int
	for page := int64(0); page < maxPages; page++ {
		out, err := p.read(ctx, s, c.Target, "requestsOf", s.Account, big.NewInt(page*pageSize), big.NewInt(pageSize))
		if err != nil {
			return nil, false, err
		}
		rows := *abi.ConvertType(out[0], new([]mellowRequest)).(*[]mellowRequest)
		if len(rows) > pageSize {
			return nil, false, errors.New("Mellow claim page exceeds requested limit")
		}
		for _, row := range rows {
			if row.Timestamp.Sign() <= 0 || row.Timestamp.BitLen() > 32 || row.Shares.Sign() <= 0 {
				return nil, false, errors.New("invalid Mellow claim request")
			}
			if row.IsClaimable && row.Assets.Sign() > 0 {
				ready = append(ready, row.Timestamp)
			}
		}
		if len(rows) < pageSize {
			return ready, len(ready) > 0, nil
		}
	}
	return nil, false, errors.New("Mellow claim request scan exceeds page limit")
}
