package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func extGet(t *testing.T, url, key string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Forwarded-Host", "app.nuttywonders.com")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestExternalRejectsMissingAndUnknownKeys(t *testing.T) {
	fake := newFakePostgREST(t)
	fake.responses["/nw_api_keys"] = []any{}
	srv, _ := newTestServer(t, fake.client())
	if code, _ := extGet(t, srv.URL+"/api/external/v1/orders", ""); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	if code, _ := extGet(t, srv.URL+"/api/external/v1/orders", "nw_live_bad"); code != 401 {
		t.Fatalf("bad key: %d", code)
	}
}

func TestExternalOrdersMaskContactsByDefault(t *testing.T) {
	fake := newFakePostgREST(t)
	fake.responses["/nw_api_keys"] = []any{map[string]any{"id": 1, "name": "k", "key_prefix": "nw_live_ab12", "show_contacts": false, "created_at": "2026-12-03T00:00:00Z"}}
	fake.responses["/orders"] = []any{map[string]any{"id": 7, "code": "NW-1", "phone_e164": "+919820012345", "customer_name": "Asha", "status": "new", "payment_status": "paid", "total_inr": 500, "address_line1": "12 Secret Rd", "city": "Mumbai", "created_at": "2026-12-03T00:00:00Z"}}
	srv, _ := newTestServer(t, fake.client())
	code, body := extGet(t, srv.URL+"/api/external/v1/orders?status=new&since=2026-12-01", "nw_live_x")
	if code != 200 {
		t.Fatalf("code %d %s", code, body)
	}
	if strings.Contains(body, "9820012345") || strings.Contains(body, "Secret") || strings.Contains(body, "payment_ref") {
		t.Fatalf("leak: %s", body)
	}
	if !strings.Contains(body, "2345") || !strings.Contains(body, "Mumbai") {
		t.Fatalf("expected masked phone and city: %s", body)
	}
	if !fake.sawRequest("status=eq.new") || !fake.sawRequest("created_at.gte.") {
		t.Fatalf("filters missing: %v", fake.requests)
	}
}

func TestExternalOrdersShowContactsWhenKeyAllows(t *testing.T) {
	fake := newFakePostgREST(t)
	fake.responses["/nw_api_keys"] = []any{map[string]any{"id": 1, "name": "k", "key_prefix": "nw_live_ab12", "show_contacts": true, "created_at": "2026-12-03T00:00:00Z"}}
	fake.responses["/orders"] = []any{map[string]any{"id": 7, "code": "NW-1", "phone_e164": "+919820012345", "customer_name": "Asha", "status": "new", "payment_status": "paid", "total_inr": 500, "created_at": "2026-12-03T00:00:00Z"}}
	srv, _ := newTestServer(t, fake.client())
	_, body := extGet(t, srv.URL+"/api/external/v1/orders", "nw_live_x")
	if !strings.Contains(body, "+919820012345") {
		t.Fatalf("expected full phone: %s", body)
	}
}

func TestExternalRejectsBadFilterAndWrites(t *testing.T) {
	fake := newFakePostgREST(t)
	fake.responses["/nw_api_keys"] = []any{map[string]any{"id": 1, "name": "k", "key_prefix": "p", "show_contacts": false, "created_at": "2026-12-03T00:00:00Z"}}
	srv, _ := newTestServer(t, fake.client())
	if code, _ := extGet(t, srv.URL+"/api/external/v1/orders?status=bogus", "nw_live_x"); code != 400 {
		t.Fatalf("status filter: %d", code)
	}
	req, _ := http.NewRequest("POST", srv.URL+"/api/external/v1/orders", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer nw_live_x")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 405 && resp.StatusCode != 404 {
		t.Fatalf("write verb allowed: %d", resp.StatusCode)
	}
}

func TestMaskHelpers(t *testing.T) {
	if maskPhone("+919820012345") != "+********2345" {
		t.Fatal(maskPhone("+919820012345"))
	}
	if maskEmail("kavita@x.com") != "k***@x.com" {
		t.Fatal(maskEmail("kavita@x.com"))
	}
}

func TestAdminKeyRoutesNeedLogin(t *testing.T) {
	fake := newFakePostgREST(t)
	srv, _ := newTestServer(t, fake.client())
	if code, _ := extGet(t, srv.URL+"/api/admin/api-keys", ""); code != 401 {
		t.Fatalf("admin keys open: %d", code)
	}
}

func TestExternalOnlyOnOwnerHost(t *testing.T) {
	fake := newFakePostgREST(t)
	fake.responses["/nw_api_keys"] = []any{map[string]any{"id": 1, "name": "k", "key_prefix": "p", "show_contacts": false, "created_at": "2026-12-03T00:00:00Z"}}
	srv, _ := newTestServer(t, fake.client())
	for _, host := range []string{"", "www.nuttywonders.com", "nuttywonders.com"} {
		req, _ := http.NewRequest("GET", srv.URL+"/api/external/v1/contract", nil)
		req.Header.Set("Authorization", "Bearer nw_live_x")
		if host != "" {
			req.Header.Set("X-Forwarded-Host", host)
		}
		resp, _ := http.DefaultClient.Do(req)
		if resp.StatusCode != 404 {
			t.Fatalf("host %q reached external API: %d", host, resp.StatusCode)
		}
	}
}
