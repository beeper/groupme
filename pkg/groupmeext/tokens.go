package groupmeext

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"go.mau.fi/util/shape"
)

type AccessTokenInfo struct {
	AppID          string
	CreatedAt      time.Time
	CreatedAtShape []string
}

type accessTokenEntry struct {
	AppID     string          `json:"app_id"`
	CreatedAt json.RawMessage `json:"created_at"`
	Current   bool            `json:"current"`
}

func parseTokenTime(raw json.RawMessage) time.Time {
	var unix float64
	if json.Unmarshal(raw, &unix) == nil && unix > 0 {
		return time.Unix(int64(unix), 0).UTC()
	}
	var str string
	if json.Unmarshal(raw, &str) != nil {
		return time.Time{}
	}
	if secs, err := strconv.ParseInt(str, 10, 64); err == nil {
		return time.Unix(secs, 0).UTC()
	}
	t, _ := time.Parse(time.RFC3339, str)
	return t
}

func CurrentAccessToken(ctx context.Context, hc *http.Client, accessToken string) (current *AccessTokenInfo, total int, responseShape []string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://v2.groupme.com/access_tokens", nil)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("X-Access-Token", accessToken)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("listing GroupMe access tokens: %w", stripURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, nil, fmt.Errorf("listing GroupMe access tokens returned HTTP %d", resp.StatusCode)
	}
	var raw bytes.Buffer
	var result struct {
		Response struct {
			AccessTokens []accessTokenEntry `json:"access_tokens"`
		} `json:"response"`
	}
	if err = json.NewDecoder(io.TeeReader(io.LimitReader(resp.Body, 1024*1024), &raw)).Decode(&result); err != nil {
		return nil, 0, nil, fmt.Errorf("invalid GroupMe access token list (shape=%s): %w", formatJSONShape(raw.Bytes(), 4), err)
	}
	for _, token := range result.Response.AccessTokens {
		if token.Current {
			info := &AccessTokenInfo{AppID: token.AppID, CreatedAt: parseTokenTime(token.CreatedAt)}
			if info.CreatedAt.IsZero() && len(token.CreatedAt) > 0 && string(bytes.TrimSpace(token.CreatedAt)) != "null" {
				info.CreatedAtShape = shape.JSON(token.CreatedAt, 2)
			}
			current = info
		}
	}
	if current == nil {
		responseShape = shape.JSON(raw.Bytes(), 4)
	}
	return current, len(result.Response.AccessTokens), responseShape, nil
}
