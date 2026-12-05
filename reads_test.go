package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAccountingSession(t *testing.T) {
	var calls int
	mux := http.NewServeMux()
	mux.HandleFunc("/ramusnet/", func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch strings.TrimPrefix(r.URL.Path, "/ramusnet/") {
		case "loaders/loadJSONtoUserWorkspaces.jsp":
			if r.Header.Get("Authorization") != "Bearer synthetic" {
				t.Error("missing tree authorization")
			}
			if r.URL.Query().Get("node") == "root" {
				fmt.Fprint(w, `[{"name":"Workspace","id":"node1","workspaceId":12,"serverDataSourceId":8}]`)
			} else {
				if r.URL.Query().Get("node") != "node1" {
					t.Error("wrong tree node")
				}
				fmt.Fprint(w, `[{"text":"period","workspaceId":12,"serverDataSourceId":8,"financialPeriodId":55}]`)
			}
		case "rest/api/v1/workspace/select/local":
			var p map[string]any
			if json.NewDecoder(r.Body).Decode(&p) != nil || p["financialPeriodId"] != float64(55) {
				t.Error("wrong selection")
			}
			fmt.Fprint(w, `{"success":true,"redirectUrl":"main.jsp?activeMenuItems="}`)
		case "main.jsp":
			fmt.Fprint(w, "private navigation HTML")
		case "loaders/loadJSONtoDocuments.jsp":
			if r.URL.Query().Get("command") != "query" || r.URL.Query().Has("unexpected") || r.Header.Get("Authorization") != "" {
				t.Error("incorrect grid request")
			}
			fmt.Fprint(w, `{"rows":[],"total":0}`)
		case "loaders/loadJSONtoMenu.jsp":
			fmt.Fprintln(w)
			fmt.Fprint(w, `{"rows":[{"text":"Group","href":false},{"text":"Statement","href":"enterReportParams.jsp?reportTypeId=123"}]}`)
		case "executeReport.jsp":
			if r.FormValue("command") != "prepareReport" || r.FormValue("ACCOUNT_NR") != "001" {
				t.Error("unexpected report form")
			}
			http.Redirect(w, r, "maintainReportProgress.jsp?reportExecutorCode=reportExecutor_1_55_ACCOUNT_TURNOVER&reportTypeCode=ACCOUNT_TURNOVER", 302)
		case "viewReportProgress.jsp":
			fmt.Fprint(w, `<input id="reportExecutorIsCompleted" value="true">`)
		case "downloadReportExportToJSON.jsp":
			fmt.Fprint(w, `{"report":{"test":"`+strings.Repeat("x", 2<<20)+`"}}`)
		default:
			t.Error("unexpected upstream path")
			http.NotFound(w, r)
		}
	})
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	base, _ := url.Parse(server.URL + "/ramusnet/")
	s := (&upstream{base: base, transport: server.Client().Transport}).newSession()
	s.token = "synthetic"
	ctx := context.Background()
	call := func(op string, p map[string]string) []byte {
		t.Helper()
		b, err := s.readData(ctx, readRequest{op, p})
		if err != nil {
			t.Fatalf("%s failed", op)
		}
		return b
	}
	if _, err := s.workspaces(ctx); err != nil {
		t.Fatal(err)
	}
	call("periods", map[string]string{"workspace": "12"})
	if _, err := s.selectPeriod(ctx, "12", "999"); err == nil {
		t.Fatal("unlisted period accepted")
	}
	call("select", map[string]string{"workspace": "12", "period": "55"})
	call("documents", map[string]string{"limit": "1", "start": "0", "page": "1", "command": "other", "unexpected": "x"})
	if menu := call("menu", nil); !s.statements["123"] || !bytes.Contains(menu, []byte("Statement")) {
		t.Fatal("report missing from wrapped menu")
	}
	before := calls
	if _, err := s.readData(ctx, readRequest{Op: "unknown"}); err == nil || calls != before {
		t.Fatal("unknown operation forwarded")
	}
	call("prepare", map[string]string{"reportTypeCode": "ACCOUNT_TURNOVER", "fromDate": "01.01.2026", "tillDate": "01.01.2026", "ACCOUNT_NR": "001"})
	job := map[string]string{"reportExecutorCode": "reportExecutor_1_55_ACCOUNT_TURNOVER"}
	if string(call("progress", job)) != `{"complete":true}` {
		t.Fatal("unsafe progress output")
	}
	var all []byte
	r := readRequest{Op: "report", Params: job}
	for i := 0; i < 4; i++ {
		frame, err := s.read(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		var row struct {
			Data []byte
			More bool
		}
		if json.Unmarshal(frame, &row) != nil || len(row.Data) > 1<<20 {
			t.Fatal("invalid chunk")
		}
		all = append(all, row.Data...)
		if !row.More {
			break
		}
		r = readRequest{Op: "next"}
	}
	if !json.Valid(all) || bytes.Count(all, []byte("x")) != 2<<20 {
		t.Fatal("export truncated")
	}
}
