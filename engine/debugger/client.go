package debugger

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client calls a debug server.
type Client struct {
	base, token string
	http        http.Client
}

// State is the reply of GET /state.
type State struct {
	Seq     int      `json:"seq"`
	Threads []Thread `json:"threads"`
}

// NewClient accepts "host:port" or a full http(s) URL.
func NewClient(addr, token string) *Client {
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	// longer than the server's long poll
	return &Client{base: strings.TrimRight(addr, "/"), token: token, http: http.Client{Timeout: 40 * time.Second}}
}

// Call sends in as JSON (if not nil) and decodes the reply into out (if not nil).
func (c *Client) Call(method, path string, in, out interface{}) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return errors.New(strings.TrimSpace(string(data)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}
