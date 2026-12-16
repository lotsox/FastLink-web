package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBackendSiblings(t *testing.T) {
	got := backendSiblings("abappls-a02.llguanglisf.com", 4)
	want := []string{
		"abappls-a01.llguanglisf.com",
		"abappls-a03.llguanglisf.com",
		"abappls-a04.llguanglisf.com",
	}
	if len(got) != len(want) {
		t.Fatalf("len=%d want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sibling[%d]=%q want %q", i, got[i], want[i])
		}
	}
	if s := backendSiblings("aflzzls-awssg13.ytcloud01.cc", 14); len(s) != 13 || s[0] != "aflzzls-awssg01.ytcloud01.cc" || s[len(s)-1] != "aflzzls-awssg14.ytcloud01.cc" {
		t.Fatalf("unexpected siblings: %v", s)
	}
	if s := backendSiblings("", 15); s != nil {
		t.Fatalf("empty cname should give nil, got %v", s)
	}
	if s := backendSiblings("no-digits.llguanglisf.com", 15); s != nil {
		t.Fatalf("no digits should give nil, got %v", s)
	}
}

func TestBackendSiblingsSkipCurrent(t *testing.T) {
	sibs := backendSiblings("abappls-a01.llguanglisf.com", 3)
	for _, s := range sibs {
		if s == "abappls-a01.llguanglisf.com" {
			t.Fatalf("current name must be skipped: %v", sibs)
		}
	}
}

func TestQueryDOHParsesCNAMEAndA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") != "x.example.com" {
			t.Fatalf("unexpected name %q", r.URL.Query().Get("name"))
		}
		w.Header().Set("Content-Type", "application/dns-json")
		_, _ = w.Write([]byte(`{"Status":0,"Answer":[
			{"type":5,"data":"abappls-a02.llguanglisf.com."},
			{"type":1,"data":"203.0.113.7"}]}`))
	}))
	defer srv.Close()

	ips, cname, err := queryDOH(context.Background(), srv.URL+"/resolve?name=%s&type=A", "x.example.com")
	if err != nil {
		t.Fatalf("queryDOH: %v", err)
	}
	if cname != "abappls-a02.llguanglisf.com" {
		t.Fatalf("cname=%q", cname)
	}
	if len(ips) != 1 || ips[0] != "203.0.113.7" {
		t.Fatalf("ips=%v", ips)
	}
}

func TestDiscoverBackendIPsEnumeratesSiblings(t *testing.T) {
	old := dohEndpoints
	defer func() { dohEndpoints = old }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		switch name {
		case "node.example.com":
			w.Write([]byte(`{"Status":3,"Answer":[{"type":5,"data":"abappls-a02.llguanglisf.com."}]}`))
		case "abappls-a01.llguanglisf.com":
			w.Write([]byte(`{"Status":0,"Answer":[{"type":1,"data":"203.0.113.11"}]}`))
		case "abappls-a03.llguanglisf.com":
			w.Write([]byte(`{"Status":0,"Answer":[{"type":1,"data":"203.0.113.13"}]}`))
		default:
			w.Write([]byte(`{"Status":3,"Answer":[]}`))
		}
	}))
	defer srv.Close()
	dohEndpoints = []string{srv.URL + "/resolve?name=%s&type=A"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips := discoverBackendIPs(ctx, "node.example.com", 4)
	got := map[string]bool{}
	for _, ip := range ips {
		got[ip] = true
	}
	for _, want := range []string{"203.0.113.11", "203.0.113.13"} {
		if !got[want] {
			t.Fatalf("missing %s in %v", want, ips)
		}
	}
}

func TestDiscoverBackendIPsDirectAReturnsWithoutEnumeration(t *testing.T) {
	old := dohEndpoints
	defer func() { dohEndpoints = old }()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte(`{"Status":0,"Answer":[{"type":1,"data":"203.0.113.5"}]}`))
	}))
	defer srv.Close()
	dohEndpoints = []string{srv.URL + "/resolve?name=%s&type=A"}

	ips := discoverBackendIPs(context.Background(), "node.example.com", 15)
	if len(ips) != 1 || ips[0] != "203.0.113.5" {
		t.Fatalf("ips=%v", ips)
	}
	if calls != 1 {
		t.Fatalf("expected single direct query, got %d calls", calls)
	}
	if !strings.Contains(ips[0], ".") {
		t.Fatal("bad ip")
	}
}
