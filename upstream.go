package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const ramusBase = "https://ramusnet.eu/ramusnet/"
const maxResponse = 20 << 20

var loginPath = regexp.MustCompile("^/ramusnet/rest/api/v1/session/execute/[a-zA-Z0-9._~-]+$")
var htmlTag = regexp.MustCompile("<[^>]*>")
var errUpstream = errors.New("RamusNet request failed")

type upstream struct {
	base               *url.URL
	transport          http.RoundTripper
	username, password string
}

type session struct {
	upstream   *upstream
	http       *http.Client
	token      string
	tree       []treeNode
	periodsFor string
	available  []period
	selected   string
	job        url.Values
	statements map[string]bool
	remainder  []byte
}

func (u *upstream) newSession() *session {
	jar, _ := cookiejar.New(nil)
	return &session{upstream: u, http: &http.Client{Transport: u.transport, Jar: jar, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (s *session) call(ctx context.Context, method, endpoint string, payload any, bearer bool, out any) error {
	var data []byte
	var err error
	if payload != nil {
		data, err = json.Marshal(payload)
		if err != nil {
			return errUpstream
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return errUpstream
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return errUpstream
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errUpstream
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse || json.Unmarshal(data, out) != nil {
		return errUpstream
	}
	return nil
}

func (s *session) login(ctx context.Context) error {
	u := s.upstream
	var init struct {
		Success   bool
		ActionURL string
	}
	if s.call(ctx, "POST", u.base.JoinPath("rest/api/v1/session/init").String(), map[string]string{"username": u.username}, false, &init) != nil || !init.Success {
		return errUpstream
	}
	action, err := u.base.Parse(init.ActionURL)
	if err != nil || action.Scheme != "https" || action.Host != u.base.Host || action.User != nil || action.RawQuery != "" || action.ForceQuery || action.Fragment != "" || action.RawPath != "" || !loginPath.MatchString(action.Path) || strings.HasSuffix(action.Path, "/.") || strings.HasSuffix(action.Path, "/..") {
		return errUpstream
	}
	var auth struct {
		Success, MustChangePass bool
		Token                   string
	}
	if s.call(ctx, "POST", action.String(), map[string]string{"password": u.password, "language": "lv"}, false, &auth) != nil || !auth.Success || auth.MustChangePass || auth.Token == "" {
		return errUpstream
	}
	s.token = auth.Token
	return nil
}

type workspace struct {
	Name   string          `json:"name"`
	ID     json.RawMessage `json:"workspaceId"`
	Source json.RawMessage `json:"serverDataSourceId"`
}

func validID(id json.RawMessage) bool {
	var n json.Number
	return len(id) > 0 && string(id) != "null" && json.Unmarshal(id, &n) == nil && regexpID.MatchString(n.String())
}

var regexpID = regexp.MustCompile("^[0-9]+$")

type treeNode struct {
	workspace
	Text     string
	Node     json.RawMessage `json:"id"`
	Children []treeNode
	Period   json.RawMessage `json:"financialPeriodId"`
}

func (n treeNode) label() string {
	name := n.Text
	if name == "" {
		name = n.Name
	}
	return strings.Join(strings.Fields(html.UnescapeString(htmlTag.ReplaceAllString(name, ""))), " ")
}

func (s *session) loadTree(ctx context.Context, q url.Values) ([]treeNode, error) {
	var raw json.RawMessage
	addr := s.upstream.base.JoinPath("loaders/loadJSONtoUserWorkspaces.jsp").String() + "?" + q.Encode()
	if err := s.call(ctx, "GET", addr, nil, true, &raw); err != nil {
		return nil, err
	}
	if len(raw) > 0 && raw[0] == '{' {
		var wrapper struct{ Rows json.RawMessage }
		if json.Unmarshal(raw, &wrapper) != nil {
			return nil, errUpstream
		}
		raw = wrapper.Rows
	}
	var rows []treeNode
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, errUpstream
	}
	return rows, nil
}

func (s *session) workspaces(ctx context.Context) ([]byte, error) {
	if s.selected != "" {
		return nil, errUpstream
	}
	tree, err := s.loadTree(ctx, url.Values{"node": {"root"}})
	if err != nil {
		return nil, err
	}
	result := make([]workspace, 0, len(tree))
	for _, r := range tree {
		if !validID(r.ID) || !validID(r.Source) {
			return nil, errUpstream
		}
		w := r.workspace
		w.Name = r.label()
		result = append(result, w)
	}
	s.tree = tree
	return json.Marshal(result)
}
