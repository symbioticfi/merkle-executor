package claims

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
)

// InfiniFiIndex discovers outstanding start timestamps. It cannot select a
// recipient, set an amount, or establish that a withdrawal is callable.
type InfiniFiIndex struct {
	client     *protocolio.Client
	deployment string
}

var deploymentCID = regexp.MustCompile(`^Qm[1-9A-HJ-NP-Za-km-z]{44}$`)

// NewInfiniFiIndex takes a Graph deployment URL ending in its immutable CID.
func NewInfiniFiIndex(endpoint string, httpClient *http.Client) (*InfiniFiIndex, error) {
	endpoint = strings.TrimRight(endpoint, "/")
	i := strings.LastIndexByte(endpoint, '/')
	if i < 0 || !deploymentCID.MatchString(endpoint[i+1:]) {
		return nil, errors.New("InfiniFi subgraph URL must end in a deployment CID")
	}
	client, err := protocolio.NewHTTP(protocolio.HTTPConfig{URL: endpoint[:i], MaxResponseBytes: 64 << 10}, httpClient)
	if err != nil {
		return nil, err
	}
	return &InfiniFiIndex{client, endpoint[i+1:]}, nil
}

const infiniFiQuery = `query Unwinds($owner: ID!, $hash: Bytes!, $first: Int!, $after: BigInt!) {
  _meta(block: {hash: $hash}) { deployment hasIndexingErrors block { hash } }
  infinifiAccount(id: $owner, block: {hash: $hash}) {
    id unwindCount
    unwinds(first: $first, orderBy: timestamp, orderDirection: asc, where: {timestamp_gt: $after}) {
      timestamp epochs
    }
  }
}`

type unwind struct {
	timestamp uint64
	epochs    uint32
}

// visitUnwinds validates a bounded page at a time at one deployment and block.
// The owner can open at most one position per timestamp. A stable count,
// increasing timestamps and the host deadline bound a scan without limiting
// the number of outstanding positions that can make progress.
func (idx *InfiniFiIndex) visitUnwinds(ctx context.Context, s provider.Snapshot, visit func([]unwind) (bool, error)) error {
	if idx == nil || idx.client == nil {
		return errors.New("InfiniFi withdrawal discovery requires chain.infinifiSubgraphUrl")
	}
	if s.BlockHash == (common.Hash{}) || s.Timestamp < epochOffset {
		return errors.New("InfiniFi withdrawal discovery requires a block hash and timestamp")
	}
	const first = 64
	owner := strings.ToLower(s.Account.Hex())
	var after, count, seen uint64
	for {
		request := map[string]any{"query": infiniFiQuery, "variables": map[string]any{
			"owner": owner, "hash": s.BlockHash.Hex(), "first": first, "after": strconv.FormatUint(after, 10),
		}}
		var reply struct {
			Data struct {
				Meta struct {
					Deployment        string
					HasIndexingErrors *bool
					Block             struct{ Hash common.Hash }
				} `json:"_meta"`
				Account json.RawMessage `json:"infinifiAccount"`
			}
			Errors []json.RawMessage
		}
		status, err := idx.client.JSON(ctx, http.MethodPost, "/"+idx.deployment, request, &reply)
		if err != nil {
			return errors.Errorf("query InfiniFi subgraph: %w", err)
		}
		meta := reply.Data.Meta
		if status != http.StatusOK || len(reply.Errors) != 0 || meta.Deployment != idx.deployment ||
			meta.HasIndexingErrors == nil || *meta.HasIndexingErrors || meta.Block.Hash != s.BlockHash {
			return errors.New("InfiniFi subgraph query failed or deployment, indexing or block mismatch")
		}
		if after == 0 && bytes.Equal(reply.Data.Account, []byte("null")) {
			return nil
		}
		var page struct {
			ID, UnwindCount string
			Unwinds         []struct{ Timestamp, Epochs string }
		}
		if json.Unmarshal(reply.Data.Account, &page) != nil || page.ID != owner || page.Unwinds == nil {
			return errors.New("invalid InfiniFi subgraph account")
		}
		n, err := strconv.ParseUint(page.UnwindCount, 10, 64)
		if err != nil || n > s.Timestamp-epochOffset+1 || (seen > 0 && n != count) {
			return errors.New("invalid or inconsistent InfiniFi unwind count")
		}
		count = n
		if uint64(len(page.Unwinds)) != min(first, count-seen) {
			return errors.New("incomplete InfiniFi unwind page")
		}
		rows := make([]unwind, 0, len(page.Unwinds))
		for _, item := range page.Unwinds {
			timestamp, timeErr := strconv.ParseUint(item.Timestamp, 10, 64)
			epochs, epochErr := strconv.ParseUint(item.Epochs, 10, 32)
			if timeErr != nil || timestamp < epochOffset || timestamp <= after || timestamp > s.Timestamp || epochErr != nil || epochs == 0 {
				return errors.New("invalid InfiniFi unwind timestamp or duration")
			}
			rows = append(rows, unwind{timestamp, uint32(epochs)})
			after = timestamp
		}
		seen += uint64(len(rows))
		if count-seen > s.Timestamp-after {
			return errors.New("impossible InfiniFi unwind count")
		}
		if len(rows) > 0 {
			stop, err := visit(rows)
			if err != nil || stop {
				return err
			}
		}
		if seen == count {
			return nil
		}
	}
}
