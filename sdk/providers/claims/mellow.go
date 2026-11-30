package claims

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

type mellowRequest struct {
	Timestamp   *big.Int
	Shares      *big.Int
	IsClaimable bool
	Assets      *big.Int
}

func (p *Provider) mellow(ctx context.Context, s provider.Snapshot, c candidate) ([]*big.Int, bool, error) {
	if s.ChainID.Cmp(big.NewInt(1)) != 0 || c.args[0].(common.Address) != s.Account {
		return nil, false, errors.New("Mellow claim requires the Ethereum account as receiver")
	}

	const pageSize = 32
	var ids []*big.Int
	for offset := int64(0); ; offset += pageSize {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		out, err := p.read(ctx, s, c.Target, "requestsOf", s.Account, big.NewInt(offset), big.NewInt(pageSize))
		if err != nil {
			return nil, false, err
		}
		rows := *abi.ConvertType(out[0], new([]mellowRequest)).(*[]mellowRequest)
		if len(rows) > pageSize {
			return nil, false, errors.New("Mellow request page exceeds requested limit")
		}
		for _, row := range rows {
			// A priced entitlement can carry assets before the batch is funded.
			if row.IsClaimable && row.Timestamp.Sign() > 0 && row.Timestamp.BitLen() <= 32 && row.Shares.Sign() > 0 {
				ids = append(ids, row.Timestamp)
			}
		}
		if len(rows) < pageSize {
			return ids, len(ids) > 0, nil
		}
	}
}
