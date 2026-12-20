package mail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSend(t *testing.T) {
	status := 200
	var got map[string]any
	var header http.Header
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, header, got = r.URL.Path, r.Header, map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"ada@example.test is bad"}`))
	}))
	defer server.Close()
	s, e := New("CosmicForge Pay <pay@example.test>", "key", "", "staging")
	if e != nil || s.base != resendURL {
		t.Fatal(e)
	}
	s.base = server.URL
	m := Message{To: "ada@example.test", Subject: "Hello", Text: `Shop <script>alert(1)</script>`, Link: "https://pay.example.test/refunds?record=1&shop=2", Button: "Open", Key: "n-1",
		Amount: "₦1,250.50", Facts: [][2]string{{"Shop", "Ada <b>Stores</b>"}}, Tag: "Waiting", Tone: "waiting", Note: "A note", Settings: "https://pay.example.test/notifications"}
	if e = s.Send(context.Background(), m); e != nil {
		t.Fatal(e)
	}
	html := got["html"].(string)
	if path != "/emails" || header.Get("Authorization") != "Bearer key" || header.Get("Idempotency-Key") != "n-1" || got["subject"] != "[staging] Hello" {
		t.Fatal(path, header, got)
	}
	if strings.Contains(html, "<script>") || !strings.Contains(html, "https://pay.example.test/refunds?record=1&amp;shop=2") {
		t.Fatal(html)
	}
	for _, want := range []string{"Ada &lt;b&gt;Stores&lt;/b&gt;", "₦1,250.50", "family=Figtree", "<!--[if !mso]><!-->", "#8f5d00", "A note", "pay.example.test/notifications"} {
		if !strings.Contains(html, want) {
			t.Errorf("the email has no %s", want)
		}
	}
	if strings.Contains(html, "ZgotmplZ") {
		t.Error("the template refused a value")
	}
	if text := got["text"].(string); !strings.Contains(text, "Amount: ₦1,250.50\nShop: Ada <b>Stores</b>\n") || !strings.Contains(text, m.Link) {
		t.Error(text)
	}
	if e = s.Send(context.Background(), Message{To: "ada@example.test", Subject: "Your security code", Text: "Type it.", Code: "012345"}); e != nil {
		t.Fatal(e)
	}
	if html, text := got["html"].(string), got["text"].(string); !strings.Contains(html, ">012345</td>") || strings.Contains(html, "<a ") || !strings.HasPrefix(text, "Type it.\n\n012345\n\nWe never") {
		t.Error(text)
	}
	for code, want := range map[int]error{429: ErrBusy, 422: ErrRefused, 400: ErrRefused} {
		status = code
		if e = s.Send(context.Background(), m); !errors.Is(e, want) {
			t.Fatalf("%d: %v", code, e)
		}
	}
	for _, code := range []int{401, 403, 409, 500, 302} {
		status = code
		e = s.Send(context.Background(), m)
		if e == nil || errors.Is(e, ErrBusy) || errors.Is(e, ErrRefused) || strings.Contains(e.Error(), "ada") {
			t.Fatalf("%d: %v", code, e)
		}
	}
	status, s.LocalURL = 200, server.URL
	if e = s.Send(context.Background(), m); e != nil || path != "/api/v1/send" || header.Get("Authorization") != "" {
		t.Fatal("the key left for the pretend inbox", e, path)
	}
	server.Close()
	if e = s.Send(context.Background(), m); e == nil || strings.Contains(e.Error(), "127.0.0.1") {
		t.Fatal(e)
	}
	if _, e = New("nobody", "", "", "local"); e == nil {
		t.Fatal("bad sender accepted")
	}
}
