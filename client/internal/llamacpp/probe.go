package llamacpp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"llmesh/pkg/upstream"
)

// getJSON decodes the JSON answer to GET path into out. found is false when
// the server answered that it has no such thing (a 4xx, or a body that is not
// the JSON expected); err is set when it gave no answer to rely on.
func (c *Client) getJSON(ctx context.Context, path string, out any) (found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.JoinURL(c.endpoint, path), nil)
	if err != nil {
		return false, err
	}
	c.applyHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return false, fmt.Errorf("%s returned %d", path, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody))
	if err != nil {
		return false, err
	}
	return json.Unmarshal(body, out) == nil, nil
}

// maxProbeBody bounds a probe's answer. /props carries the chat template and
// a multi-model server's list can be long, but neither nears this.
const maxProbeBody = 4 << 20
