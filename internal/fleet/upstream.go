package fleet

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// upstream reaches a deployment at a fixed address. Requests come addressed as
// to a worker, http://worker/v1/...; they go to the deployment's URL with the
// model the server knows, and the answers name the router's model.
type upstream struct {
	base *url.URL
	// model is what the server calls the model, and name what the router does.
	model, name string
	key         string
	// rt makes the requests.
	rt http.RoundTripper
	// served matches the server's model as the value of a "model" field.
	served *regexp.Regexp
	rename []byte
}

func newUpstream(m *config.Model, d *config.Deployment) (*upstream, error) {
	base, err := url.Parse(d.URL)
	if err != nil {
		return nil, err
	}
	u := &upstream{base: base, model: d.UpstreamModel, name: m.Name}
	if d.APIKeyFile != "" {
		raw, err := os.ReadFile(d.APIKeyFile)
		if err != nil {
			return nil, err
		}
		if u.key = strings.TrimSpace(string(raw)); u.key == "" {
			return nil, fmt.Errorf("%s holds no key", d.APIKeyFile)
		}
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = d.Slots + 2
	u.rt = t
	// UPSTREAM_MODEL has no character JSON escapes.
	u.served = regexp.MustCompile(`("model"\s*:\s*)` + regexp.QuoteMeta(strconv.Quote(u.model)))
	u.rename = append([]byte("${1}"), strconv.Quote(u.name)...)
	return u, nil
}

// at is the server's address for a path under /v1.
func (u *upstream) at(path string) (*url.URL, error) {
	rest, ok := strings.CutPrefix(path, "/v1/")
	if !ok || slices.Contains(strings.Split(rest, "/"), "..") {
		return nil, fmt.Errorf("%s is not under /v1/", path)
	}
	to := *u.base
	to.Path, to.RawPath = strings.TrimSuffix(to.Path, "/")+"/"+rest, ""
	return &to, nil
}

// RoundTrip sends a request meant for a worker's engine to the server.
func (u *upstream) RoundTrip(r *http.Request) (*http.Response, error) {
	to, err := u.at(r.URL.Path)
	if err != nil {
		return nil, err
	}
	out := r.Clone(r.Context())
	out.URL, out.Host = to, ""
	if u.key != "" {
		out.Header.Set("Authorization", "Bearer "+u.key)
	}
	if r.Body != nil && r.Body != http.NoBody && u.model != u.name {
		raw, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		if raw, err = u.rewriteRequest(raw); err != nil {
			return nil, err
		}
		out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		out.GetBody = nil
	}
	resp, err := u.rt.RoundTrip(out)
	if err != nil || u.model == u.name {
		return resp, err
	}
	resp.Body = &renamer{src: bufio.NewReader(resp.Body), body: resp.Body, served: u.served, rename: u.rename}
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	return resp, nil
}

// rewriteRequest names the server's model in a request body.
func (u *upstream) rewriteRequest(raw []byte) ([]byte, error) {
	var b map[string]json.RawMessage
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("request body: %w", err)
	}
	if _, ok := b["model"]; !ok {
		return raw, nil
	}
	b["model"], _ = json.Marshal(u.model) // a string; cannot fail
	return json.Marshal(b)
}

// renamer puts the router's model name in place of the server's wherever a
// "model" field has it, as in a response, an event's "message" or
// "response", or an error. It works a line at a time, so that a stream's
// events pass as soon as they arrive. Inside JSON strings quotes are escaped,
// so text that only mentions the model is left alone.
type renamer struct {
	src    *bufio.Reader
	body   io.Closer
	served *regexp.Regexp
	rename []byte
	buf    []byte
	err    error
}

func (r *renamer) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		line, err := r.src.ReadBytes('\n')
		r.buf, r.err = r.served.ReplaceAll(line, r.rename), err
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *renamer) Close() error { return r.body.Close() }

// check asks the server for its models. It is healthy if it answers and lists
// the deployment's.
func (u *upstream) check(ctx context.Context) error {
	to, err := u.at("/v1/models")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, to.String(), nil)
	if err != nil {
		return err
	}
	if u.key != "" {
		req.Header.Set("Authorization", "Bearer "+u.key)
	}
	resp, err := u.rt.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("models: %s", resp.Status)
	}
	var list struct {
		Data []modelID `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list); err != nil {
		return fmt.Errorf("models: %w", err)
	}
	if !slices.Contains(list.Data, modelID{u.model}) {
		return errors.New("the server does not list " + u.model)
	}
	return nil
}

type modelID struct {
	ID string `json:"id"`
}
