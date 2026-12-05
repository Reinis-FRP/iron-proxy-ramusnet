package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Read arguments travel over the private lease socket. The ticket carried
// through iron-proxy authorizes exactly this operation and its arguments.
type readRequest struct {
	Op     string            `json:"op"`
	Params map[string]string `json:"params"`
}

type period struct {
	Name      string          `json:"name"`
	ID        json.RawMessage `json:"financialPeriodId"`
	Workspace json.RawMessage `json:"workspaceId"`
	Source    json.RawMessage `json:"serverDataSourceId"`
}

func idText(v json.RawMessage) string {
	var n json.Number
	if !validID(v) || json.Unmarshal(v, &n) != nil {
		return ""
	}
	return n.String()
}
func (s *session) listPeriods(ctx context.Context, id string) ([]byte, error) {
	if s.selected != "" || !regexpID.MatchString(id) {
		return nil, errUpstream
	}
	var found *treeNode
	for i := range s.tree {
		if idText(s.tree[i].ID) == id {
			if found != nil {
				return nil, errUpstream
			}
			found = &s.tree[i]
		}
	}
	if found == nil {
		return nil, errUpstream
	}
	children := found.Children
	if children == nil {
		var node string
		if json.Unmarshal(found.Node, &node) != nil {
			node = idText(found.Node)
		}
		if node == "" {
			return nil, errUpstream
		}
		var err error
		children, err = s.loadTree(ctx, url.Values{"node": {node}, "workspaceId": {id}, "serverDataSourceId": {idText(found.Source)}})
		if err != nil {
			return nil, err
		}
	}
	periods := make([]period, 0, len(children))
	for _, r := range children {
		if !validID(r.Period) || idText(r.ID) != id || idText(r.Source) != idText(found.Source) {
			return nil, errUpstream
		}
		periods = append(periods, period{r.label(), r.Period, r.ID, r.Source})
	}
	s.periodsFor = id
	s.available = periods
	return json.Marshal(periods)
}

func (s *session) selectPeriod(ctx context.Context, w, id string) ([]byte, error) {
	if s.selected != "" || w != s.periodsFor || !regexpID.MatchString(id) {
		return nil, errUpstream
	}
	var found *period
	for i := range s.available {
		if idText(s.available[i].ID) == id {
			if found != nil {
				return nil, errUpstream
			}
			found = &s.available[i]
		}
	}
	if found == nil {
		return nil, errUpstream
	}
	payload := map[string]any{"workspaceId": found.Workspace, "financialPeriodId": found.ID, "serverDataSourceId": found.Source, "serverWebApiId": nil}
	var result struct {
		Success     bool
		RedirectURL string
	}
	base := s.upstream.base
	if s.call(ctx, "POST", base.JoinPath("rest/api/v1/workspace/select/local").String(), payload, true, &result) != nil || !result.Success {
		return nil, errUpstream
	}
	dest, err := base.Parse(result.RedirectURL)
	if err != nil || !sameEndpoint(base, dest, "main.jsp") || (dest.RawQuery != "" && dest.RawQuery != "activeMenuItems=") {
		return nil, errUpstream
	}
	data, _, err := s.request(ctx, "main.jsp", dest.Query(), nil, false)
	if err != nil || (bytes.Contains(data, []byte("enterLogin.jsp")) && bytes.Contains(data, []byte("expired=true"))) {
		return nil, errUpstream
	}
	s.token = ""
	s.selected = id
	s.tree = nil
	s.available = nil
	return []byte(`{"ready":true}`), nil
}

func sameEndpoint(base, u *url.URL, path string) bool {
	return u.Scheme == base.Scheme && u.Host == base.Host && u.User == nil && u.Fragment == "" && u.RawPath == "" && u.Path == base.JoinPath(path).Path
}

// All callers supply a fixed application endpoint. Redirects are inspected
// only for report preparation; upstream headers never leave the daemon.
func (s *session) request(ctx context.Context, path string, q, form url.Values, redirect bool) ([]byte, *url.URL, error) {
	u := s.upstream.base.JoinPath(path)
	u.RawQuery = q.Encode()
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, nil, errUpstream
	}
	req.Header.Set("Accept", "application/json, text/html, */*")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, nil, errUpstream
	}
	defer resp.Body.Close()
	if redirect {
		if resp.StatusCode != 302 && resp.StatusCode != 303 {
			return nil, nil, errUpstream
		}
		dest, err := resp.Location()
		if err != nil || !sameEndpoint(s.upstream.base, dest, "maintainReportProgress.jsp") {
			return nil, nil, errUpstream
		}
		return nil, dest, nil
	}
	if resp.StatusCode != 200 {
		return nil, nil, errUpstream
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return nil, nil, errUpstream
	}
	return data, nil, nil
}

const docFilters = "queryDocumentId nr fullTextPattern fromDate tillDate queryDocumentTypeCodes accountNr personPattern confirmed showNotPay showPartlyPay showCompletelyPay"
const assetFilters = "workspaceFixedAssetsPeriodId personFixedAssetId departmentFixedAssetId groupFixedAssetId barcodeFixedAsset fromInventoryDate tillInventoryDate isInventory isNotInventory fromCancelledDate tillCancelledDate searchPhrase"

func (s *session) grid(ctx context.Context, op string, p map[string]string) ([]byte, error) {
	path, filters := "loaders/loadJSONtoDocuments.jsp", docFilters
	q := url.Values{}
	if op == "assets" {
		path = "loaders/loadJSONtoFixedAssetsGrid.jsp"
		filters = assetFilters
	} else {
		for k, v := range map[string]string{"command": "query", "documentOrder": "DATE_DESC", "defaultDocumentTypeCode": "", "showTotalLength": "true", "documentIdQuery": "DOCUMENT_ID"} {
			q.Set(k, v)
		}
	}
	for _, key := range strings.Fields(filters) {
		if v, ok := p[key]; ok {
			q.Set(key, v)
		}
	}
	for _, key := range []string{"start", "page", "limit"} {
		n, err := strconv.Atoi(p[key])
		if err != nil || n < 0 || (key != "start" && n < 1) || (key == "limit" && n > 200) {
			return nil, errUpstream
		}
		q.Set(key, strconv.Itoa(n))
	}
	data, _, err := s.request(ctx, path, q, nil, false)
	if err != nil || !json.Valid(data) {
		return nil, errUpstream
	}
	return data, nil
}

func (s *session) menu(ctx context.Context) ([]byte, error) {
	data, _, err := s.request(ctx, "loaders/loadJSONtoMenu.jsp", url.Values{"node": {"atskaites"}, "activeMenuItems": {""}, "language": {"lv"}}, nil, false)
	if err != nil {
		return nil, err
	}
	// JSP responses can start with whitespace before the rows envelope.
	data = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(data), []byte{0xef, 0xbb, 0xbf}))
	var raw []struct{ Text, Name, Href json.RawMessage }
	if len(data) > 0 && data[0] == '{' {
		var wrap struct{ Rows json.RawMessage }
		if json.Unmarshal(data, &wrap) != nil {
			return nil, errUpstream
		}
		data = wrap.Rows
	}
	if json.Unmarshal(data, &raw) != nil || raw == nil {
		return nil, errUpstream
	}
	result := []map[string]string{}
	s.statements = map[string]bool{}
	for _, r := range raw {
		var href string
		if json.Unmarshal(r.Href, &href) != nil || href == "" {
			continue
		}
		u, err := s.upstream.base.Parse(href)
		if err != nil || !sameEndpoint(s.upstream.base, u, "enterReportParams.jsp") {
			continue
		}
		q := u.Query()
		if id := q.Get("reportTypeId"); regexpID.MatchString(id) && q.Get("reportTypeCode") == "" {
			s.statements[id] = true
			q = url.Values{"reportTypeId": {id}}
		} else if q.Get("reportTypeCode") == "ACCOUNT_TURNOVER" && q.Get("reportTypeId") == "" {
			q = url.Values{"reportTypeCode": {"ACCOUNT_TURNOVER"}}
		} else {
			continue
		}
		var name string
		if json.Unmarshal(r.Text, &name) != nil || name == "" {
			if json.Unmarshal(r.Name, &name) != nil {
				return nil, errUpstream
			}
		}
		result = append(result, map[string]string{"text": name, "href": "enterReportParams.jsp?" + q.Encode()})
	}
	return json.Marshal(result)
}

var stateRE = regexp.MustCompile(`id="reportExecutorIsCompleted"\s+value="(true|false)"`)
var errorRE = regexp.MustCompile(`class=["'][^"']*errorText`)

func (s *session) prepare(ctx context.Context, p map[string]string) ([]byte, error) {
	if s.job != nil {
		return nil, errUpstream
	}
	start, e1 := time.Parse("02.01.2006", p["fromDate"])
	end, e2 := time.Parse("02.01.2006", p["tillDate"])
	if e1 != nil || e2 != nil || end.Before(start) {
		return nil, errUpstream
	}
	key, value := "reportTypeCode", p["reportTypeCode"]
	f := url.Values{"command": {"prepareReport"}, "reportTypeCode": {""}, "reportTypeId": {""}, "currency": {""}, "languageSelect": {"lv"}, "displayCurrency": {"on"}, "reportInFinancialPeriod": {"on"}, "reportTypeSettingId": {""}, "reportTypeSettingName": {""}}
	for _, k := range []string{"fromDate", "tillDate"} {
		f.Set(k, p[k])
		f.Set("value-"+k, p[k])
	}
	switch value {
	case "ACCOUNT_PLAN_TURNOVER":
		f.Set("element0", "ACCOUNT")
		f.Set("displayAllBalance", "on")
		for _, k := range strings.Fields("element1 accountValue ACCOUNT_NR debetAccount creditAccount accountsValue accountsNr exceptAccountsValue exceptAccountsNr") {
			f.Set(k, "")
		}
	case "ACCOUNT_TURNOVER":
		if p["ACCOUNT_NR"] == "" {
			return nil, errUpstream
		}
		f.Set("accountValue", p["ACCOUNT_NR"])
		f.Set("ACCOUNT_NR", p["ACCOUNT_NR"])
	case "":
		key, value = "reportTypeId", p["reportTypeId"]
		if !s.statements[value] {
			return nil, errUpstream
		}
	default:
		return nil, errUpstream
	}
	f.Set(key, value)
	_, u, err := s.request(ctx, "executeReport.jsp", nil, f, true)
	if err != nil {
		return nil, err
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q) != 2 || len(q[key]) != 1 || q.Get(key) != value || len(q["reportExecutorCode"]) != 1 {
		return nil, errUpstream
	}
	executor := q.Get("reportExecutorCode")
	parts := strings.SplitN(strings.TrimPrefix(executor, "reportExecutor_"), "_", 3)
	if !strings.HasPrefix(executor, "reportExecutor_") || len(parts) != 3 || !regexpID.MatchString(parts[0]) || parts[1] != s.selected || parts[2] != value {
		return nil, errUpstream
	}
	s.job = q
	return json.Marshal(map[string]string{"location": "maintainReportProgress.jsp?" + q.Encode()})
}

func (s *session) readData(ctx context.Context, r readRequest) ([]byte, error) {
	p := r.Params
	switch r.Op {
	case "periods":
		return s.listPeriods(ctx, p["workspace"])
	case "select":
		return s.selectPeriod(ctx, p["workspace"], p["period"])
	}
	if s.selected == "" {
		return nil, errUpstream
	}
	switch r.Op {
	case "documents", "assets":
		return s.grid(ctx, r.Op, p)
	case "menu":
		return s.menu(ctx)
	case "formats", "accounts":
		path, q := "loaders/loadExportFormats.jsp", url.Values{"exportType": {"ACCOUNT"}}
		if r.Op == "accounts" {
			format := p["exportFormatCode"]
			if format != "ACCOUNT_XML" && format != "ACCOUNT_XLS" {
				return nil, errUpstream
			}
			path, q = "exportAccounts.jsp", url.Values{"exportFormatCode": {format}}
		}
		data, _, err := s.request(ctx, path, q, nil, false)
		if err != nil {
			return nil, err
		}
		if r.Op == "formats" && !json.Valid(data) {
			return nil, errUpstream
		}
		if r.Op == "accounts" {
			if p["exportFormatCode"] == "ACCOUNT_XLS" && !bytes.HasPrefix(data, []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}) {
				return nil, errUpstream
			}
			if p["exportFormatCode"] == "ACCOUNT_XML" && !bytes.Contains(data, []byte("<accountPlan")) {
				return nil, errUpstream
			}
		}
		return data, nil
	case "prepare":
		return s.prepare(ctx, p)
	case "progress", "report":
		if s.job == nil || p["reportExecutorCode"] != s.job.Get("reportExecutorCode") {
			return nil, errUpstream
		}
		if r.Op == "progress" {
			data, _, err := s.request(ctx, "viewReportProgress.jsp", s.job, nil, false)
			state := stateRE.FindSubmatch(data)
			if err != nil || len(state) != 2 || errorRE.Match(data) {
				return nil, errUpstream
			}
			return json.Marshal(map[string]bool{"complete": string(state[1]) == "true"})
		}
		data, _, err := s.request(ctx, "downloadReportExportToJSON.jsp", url.Values{"reportExecutorCode": {s.job.Get("reportExecutorCode")}}, nil, false)
		if err != nil || !json.Valid(data) {
			return nil, errUpstream
		}
		s.job = nil
		return data, nil
	default:
		return nil, errUpstream
	}
}

func (s *session) read(ctx context.Context, r readRequest) ([]byte, error) {
	// The transform's gRPC client accepts messages up to 4 MiB. Keep each
	// JSON/base64 frame below that while preserving the original export bytes.
	const chunk = 1 << 20
	var data []byte
	if r.Op == "next" {
		if len(s.remainder) == 0 {
			return nil, errUpstream
		}
		data = s.remainder
	} else {
		if len(s.remainder) > 0 {
			return nil, errUpstream
		}
		var err error
		data, err = s.readData(ctx, r)
		if err != nil {
			return nil, err
		}
	}
	n := min(chunk, len(data))
	s.remainder = data[n:]
	more := len(s.remainder) > 0
	if !more {
		s.remainder = nil
	}
	return json.Marshal(struct {
		Data []byte `json:"data"`
		More bool   `json:"more"`
	}{data[:n], more})
}
