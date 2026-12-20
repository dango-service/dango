package silo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

func (c *Client) get(ctx context.Context, endpoint string, q url.Values, out any) error {
	u := c.base + "/api/v2/" + endpoint
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+c.token)
	r.Header.Set("Accept", "application/json")
	r.Header.Set("X-Silo-Client", "Dango")
	if c.profile != "" {
		r.Header.Set("X-Profile-Id", c.profile)
	}
	res, err := c.http.Do(r)
	if err != nil {
		return fmt.Errorf("Silo request failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return &HTTPError{StatusCode: res.StatusCode, Endpoint: endpoint, RetryAfter: parseRetryAfter(res.Header.Get("Retry-After"), time.Now())}
	}
	const maxBody = 8 << 20
	limited := &io.LimitedReader{R: res.Body, N: maxBody + 1}
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return fmt.Errorf("invalid Silo v2 response for %s: %w", endpoint, err)
	}
	if _, err := io.Copy(io.Discard, limited); err != nil {
		return fmt.Errorf("Silo response read failed: %w", err)
	}
	if limited.N == 0 {
		return fmt.Errorf("Silo response exceeds 8 MiB")
	}
	return nil
}
