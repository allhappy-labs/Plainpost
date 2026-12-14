package mirror

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
)

// SearchV2 is NodeSyncClient.searchV2 (P6-n): POST /v1/search with node-sync.search-request.v2, retried as a read
// (execute's retry; the lane replays a lost answer's sequence), the page read strictly. A request the codec
// refuses (a query past 4096 bytes, no mailbox) fails before anything is sent.
func (c *Client) SearchV2(ctx context.Context, request wire.SearchRequest) (wire.SearchPage, error) {
	body, err := wire.EncodeSearchRequestV2(request)
	if err != nil {
		return wire.SearchPage{}, err
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "POST", Path: wire.SearchPath, Body: body}, true)
	if err != nil {
		return wire.SearchPage{}, err
	}
	page, err := wire.DecodeSearchPageV2(response.Body)
	if err != nil {
		return wire.SearchPage{}, decodeFailure(response, err)
	}
	return page, nil
}

// HasFeature is whether the Node lists feature in GET /v1/capabilities (a Node without the route has none).
func (c *Client) HasFeature(ctx context.Context, feature string) (bool, error) {
	return c.hasFeature(ctx, feature)
}
