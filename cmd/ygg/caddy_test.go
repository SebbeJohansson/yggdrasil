package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCaddyRoutesServeEveryPartAtItsURL(t *testing.T) {
	t.Setenv("YGG_NORN_URL", "http://127.0.0.1:9771/")
	t.Setenv("YGG_SAGA_URL", "http://example.test/saga")
	var b bytes.Buffer
	if err := caddyRoutes(&b); err != nil {
		t.Fatal(err)
	}
	text := b.String()
	for _, want := range []string{
		"handle_path /ygg/hlidskjalf/* {\n\treverse_proxy 127.0.0.1:8784 {\n\t\tflush_interval -1\n\t}\n}",
		"handle_path /ygg/norn/* {\n\treverse_proxy 127.0.0.1:9771 {",
		"# saga: YGG_SAGA_URL (http://example.test/saga) is not a plain address",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %q in\n%s", want, text)
		}
	}
	if strings.Index(text, "/ygg/dellingr/") > strings.Index(text, "/ygg/norn/") {
		t.Fatalf("parts by name:\n%s", text)
	}
}
