package scaleset

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const runnerScaleSetsAPIPath = "_apis/runtime/runnerscalesets"

type runnerScaleSetWriteRoundTripper struct {
	base http.RoundTripper
}

func (rt *runnerScaleSetWriteRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.Body != nil && shouldFixRunnerScaleSetBody(req.URL) &&
		(req.Method == http.MethodPost || req.Method == http.MethodPatch) {
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(body) > 0 {
			fixed, err := fixRunnerScaleSetWriteBody(body)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(fixed, body) {
				body = fixed
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
			req.ContentLength = int64(len(body))
			if req.Header.Get("Content-Type") == "" {
				req.Header.Set("Content-Type", "application/json")
			}
		}
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func shouldFixRunnerScaleSetBody(u *url.URL) bool {
	if u == nil {
		return false
	}
	path := u.EscapedPath()
	idx := strings.Index(path, runnerScaleSetsAPIPath)
	if idx < 0 {
		return false
	}
	tail := strings.TrimPrefix(path[idx+len(runnerScaleSetsAPIPath):], "/")
	if tail == "" {
		return true
	}
	if strings.Contains(tail, "/") {
		return false
	}
	return true
}

// actions/scaleset marshals createdOn even when zero; GitHub rejects the payload.
func fixRunnerScaleSetWriteBody(body []byte) ([]byte, error) {
	return fixRunnerScaleSetFields(body)
}

func fixRunnerScaleSetFields(body []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return body, nil
	}
	changed := false
	if co, ok := fields["createdOn"]; ok && isZeroCreatedOnJSON(co) {
		delete(fields, "createdOn")
		changed = true
	}
	if !changed {
		return body, nil
	}
	return json.Marshal(fields)
}

func isZeroCreatedOnJSON(co json.RawMessage) bool {
	var t time.Time
	if err := json.Unmarshal(co, &t); err != nil {
		return false
	}
	return t.IsZero() || t.Year() < 2000
}

func chainRunnerScaleSetWrite(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &runnerScaleSetWriteRoundTripper{base: base}
}