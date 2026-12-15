package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// raw sends a JSON body as written and returns the answer as written: these
// tests are about digits, so nothing may pass through a float64 on the way.
func raw(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", "acme")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func rawOK(t *testing.T, method, url, body string) string {
	t.Helper()
	status, out := raw(t, method, url, body)
	if status != 200 {
		t.Fatalf("%s %s: %d %s", method, url, status, out)
	}
	return out
}

// exactRows queries a projection and keeps every number's digits.
func exactRows(t *testing.T, url, name, body string) []map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(rawOK(t, "POST", url+"/v1/query/"+name, body)))
	dec.UseNumber()
	var out struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Rows
}

const (
	big    = "9007199254740993"               // 2^53 + 1: not a float64
	bigger = "1152921504606846977"            // 2^60 + 1
	huge   = "123456789012345678901234567890" // not an int64 either
)

// The log keeps a number as it was sent (#10): past 2^53 a float64 is another
// number, and the log is the one copy nothing can rebuild.
func TestLogKeepsNumbersAsSent(t *testing.T) {
	srv := newTestServer(t)
	payload := `{"orderId":` + big + `,"nested":{"id":` + bigger + `},"huge":` + huge + `,"price":0.1,"list":[` + big + `]}`
	out := rawOK(t, "POST", srv.URL+"/v1/streams/o1",
		`{"expectedVersion":0,"events":[{"type":"OrderPlaced","actor":"t","payload":`+payload+`,"metadata":{"trace":`+big+`}}]}`)
	read := rawOK(t, "GET", srv.URL+"/v1/streams/o1", "")
	all := rawOK(t, "GET", srv.URL+"/v1/events", "")
	for what, body := range map[string]string{"append response": out, "stream read": read, "log read": all} {
		for _, want := range []string{`"orderId":` + big, `"id":` + bigger, `"huge":` + huge, `"price":0.1`, `"list":[` + big + `]`, `"trace":` + big} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lost %s: %s", what, want, body)
			}
		}
	}
}

// A view holds the number the event carries, by the column's type.
func TestFoldKeepsLargeIntegers(t *testing.T) {
	srv := newTestServer(t)
	rawOK(t, "PUT", srv.URL+"/v1/projections", `{"name":"orders","columns":{"order_id":"integer","order_text":"text","amount":"real","qty":"integer","units":"integer"},
		"on":{"OrderPlaced":{"op":"upsert","set":{"order_id":"$.orderId","order_text":"$.orderId","amount":"$.amount","qty":"$.qty"},"inc":{"units":"$.units"}}}}`)
	rawOK(t, "PUT", srv.URL+"/v1/policies", `{"name":"orders","role":"*"}`)
	rawOK(t, "POST", srv.URL+"/v1/streams/o1", `{"expectedVersion":0,"events":[
		{"type":"OrderPlaced","actor":"t","payload":{"orderId":`+big+`,"amount":0.1,"qty":42,"units":`+big+`}},
		{"type":"OrderPlaced","actor":"t","payload":{"orderId":`+big+`,"amount":2,"qty":1e3,"units":2}}]}`)

	rows := exactRows(t, srv.URL, "orders", `{}`)
	if len(rows) != 1 {
		t.Fatalf("rows: %v", rows)
	}
	r := rows[0]
	for col, want := range map[string]string{"order_id": big, "order_text": big, "amount": "2", "qty": "1000", "units": "9007199254740995"} {
		got, _ := r[col].(json.Number)
		if s, ok := r[col].(string); ok {
			got = json.Number(s)
		}
		if string(got) != want {
			t.Errorf("%s = %v, want %s", col, r[col], want)
		}
	}
	// a filter compares the number that was written, not its float64
	if got := exactRows(t, srv.URL, "orders", `{"where":{"order_id":{"eq":`+big+`}}}`); len(got) != 1 {
		t.Errorf("eq %s found %d rows", big, len(got))
	}
	if got := exactRows(t, srv.URL, "orders", `{"where":{"order_id":{"eq":9007199254740992}}}`); len(got) != 0 {
		t.Errorf("eq 9007199254740992 found the row of %s", big)
	}
	if got := exactRows(t, srv.URL, "orders", `{"where":{"order_id":{"in":[1,`+big+`]}},"limit":1,"offset":0}`); len(got) != 1 {
		t.Errorf("in [...] found %d rows", len(got))
	}
	// a rebuild folds the stored text: same view
	rawOK(t, "POST", srv.URL+"/admin/rebuild", `{}`)
	if again := exactRows(t, srv.URL, "orders", `{}`); len(again) != 1 || again[0]["order_id"] != r["order_id"] || again[0]["units"] != r["units"] {
		t.Errorf("after rebuild: %v", again)
	}
}

// Two ids past 2^53 are two rows, and a whole number an integer column cannot
// hold is skipped, never rounded into it.
func TestLargeKeysAndOutOfRangeIntegers(t *testing.T) {
	srv := newTestServer(t)
	rawOK(t, "PUT", srv.URL+"/v1/projections", `{"name":"skus","columns":{"n":"integer","code":"integer"},
		"on":{"Moved":{"op":"upsert","key":"$.sku","set":{"code":"$.code"},"inc":{"n":1}}}}`)
	rawOK(t, "PUT", srv.URL+"/v1/policies", `{"name":"skus","role":"*"}`)
	out := rawOK(t, "POST", srv.URL+"/v1/streams/m1", `{"expectedVersion":0,"events":[
		{"type":"Moved","actor":"t","payload":{"sku":9007199254740992,"code":1}},
		{"type":"Moved","actor":"t","payload":{"sku":`+big+`,"code":2}},
		{"type":"Moved","actor":"t","payload":{"sku":`+huge+`,"code":3}}]}`)
	if !strings.Contains(out, `"projected":true`) {
		t.Fatalf("large keys were not folded: %s", out)
	}
	ids := map[string]bool{}
	for _, r := range exactRows(t, srv.URL, "skus", `{}`) {
		ids[r["id"].(string)] = true
	}
	for _, want := range []string{"9007199254740992", big, huge} {
		if !ids[want] {
			t.Errorf("no row for key %s: %v", want, ids)
		}
	}
	out = rawOK(t, "POST", srv.URL+"/v1/streams/m2", `{"expectedVersion":0,"events":[{"type":"Moved","actor":"t","payload":{"sku":"x","code":`+huge+`}}]}`)
	if !strings.Contains(out, `"projected":false`) {
		t.Errorf("an integer the column cannot hold was folded: %s", out)
	}
	if got := exactRows(t, srv.URL, "skus", `{"where":{"id":{"eq":"x"}}}`); len(got) != 0 {
		t.Errorf("a row was written for it: %v", got)
	}
}
