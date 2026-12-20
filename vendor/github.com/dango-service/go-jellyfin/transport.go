package jellyfin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

func (c *Client) doRequest(ctx context.Context, method, path string, body io.Reader, contentType string, v any) (*Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("jellyfin: context error: %w", err)
	}

	urlStr := path
	if !strings.HasPrefix(urlStr, "http://") && !strings.HasPrefix(urlStr, "https://") {
		urlStr = c.baseURL + "/" + strings.TrimLeft(path, "/")
	}

	req, err := http.NewRequestWithContext(ctx, method, urlStr, body)
	if err != nil {
		return nil, fmt.Errorf("jellyfin: create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	if c.token != "" {
		req.Header.Set("Authorization", c.MediaBrowserAuthHeader())
		req.Header.Set("X-Emby-Token", c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("jellyfin: request canceled: %w", ctxErr)
		}
		return nil, fmt.Errorf("jellyfin: execute request: %w", err)
	}
	defer resp.Body.Close()

	response := &Response{Response: resp}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return response, c.handleErrorResponse(resp)
	}

	if v != nil {
		limitedReader := io.LimitReader(resp.Body, c.maxBodyBytes)
		if err := json.NewDecoder(limitedReader).Decode(v); err != nil {
			return response, fmt.Errorf("jellyfin: decode response: %w", err)
		}
	}

	return response, nil
}

func (c *Client) handleErrorResponse(resp *http.Response) error {
	limitedReader := io.LimitReader(resp.Body, c.maxBodyBytes)
	errResp := &ErrorResponse{
		StatusCode: resp.StatusCode,
	}

	_ = json.NewDecoder(limitedReader).Decode(errResp)

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		errResp.Err = ErrUnauthorized
	case http.StatusForbidden:
		errResp.Err = ErrForbidden
	case http.StatusNotFound:
		errResp.Err = ErrNotFound
	case http.StatusBadRequest:
		errResp.Err = ErrBadRequest
	default:
		errResp.Err = fmt.Errorf("jellyfin: HTTP %d", resp.StatusCode)
	}

	return errResp
}
