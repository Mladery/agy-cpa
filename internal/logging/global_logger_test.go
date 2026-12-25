package logging

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

func TestLogFormatterPrintsVersionField(t *testing.T) {
	entry := log.NewEntry(log.New())
	entry.Time = time.Date(2026, 6, 9, 11, 10, 2, 0, time.Local)
	entry.Level = log.InfoLevel
	entry.Message = "fetched latest antigravity version"
	entry.Data["version"] = "2.1.0"

	formatted, errFormat := (&LogFormatter{}).Format(entry)
	if errFormat != nil {
		t.Fatalf("Format() error = %v", errFormat)
	}

	line := string(formatted)
	if !strings.Contains(line, "version=2.1.0") {
		t.Fatalf("formatted line %q missing version field", line)
	}
}

func TestLogFormatterPrintsMediaForwardingFields(t *testing.T) {
	entry := log.NewEntry(log.New())
	entry.Time = time.Date(2026, 7, 25, 7, 36, 4, 0, time.Local)
	entry.Level = log.InfoLevel
	entry.Message = "codex live remote media forwarding started"
	entry.Data["credential"] = "Voice credential\nsecondary"
	entry.Data["connection"] = "via socks5 proxy"
	entry.Data["proxy_scheme"] = "socks5"
	entry.Data["remote_transport"] = "tcp"
	entry.Data["media_session_id"] = "media-session-id"
	entry.Data["call_id"] = "call-id"
	entry.Data["peer"] = "remote"
	entry.Data["state"] = "connected"

	formatted, errFormat := (&LogFormatter{}).Format(entry)
	if errFormat != nil {
		t.Fatalf("Format() error = %v", errFormat)
	}

	line := string(formatted)
	for _, want := range []string{
		`credential="Voice credential\nsecondary"`,
		`connection="via socks5 proxy"`,
		`proxy_scheme="socks5"`,
		`remote_transport="tcp"`,
		`media_session_id="media-session-id"`,
		`call_id="call-id"`,
		`peer="remote"`,
		`state="connected"`,
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("formatted line %q missing %s", line, want)
		}
	}
	if strings.Count(line, "\n") != 1 {
		t.Fatalf("formatted line contains an unescaped newline: %q", line)
	}
}

func TestLogFormatterPrintsPluginFields(t *testing.T) {
	entry := log.NewEntry(log.New())
	entry.Time = time.Date(2026, 6, 25, 20, 10, 0, 0, time.Local)
	entry.Level = log.InfoLevel
	entry.Message = "pluginhost: plugin loaded"
	entry.Data["plugin_id"] = "sample-provider"
	entry.Data["plugin_name"] = "Sample Provider"
	entry.Data["version"] = "0.2.0"
	entry.Data["active_version"] = "0.1.0"
	entry.Data["retired_version"] = "0.2.0"
	entry.Data["path"] = "plugins/windows/amd64/sample-provider-v0.2.0.dll"
	entry.Data["active_path"] = "plugins/windows/amd64/sample-provider-v0.1.0.dll"
	entry.Data["retired_path"] = "plugins/windows/amd64/sample-provider-v0.2.0.dll"

	formatted, errFormat := (&LogFormatter{}).Format(entry)
	if errFormat != nil {
		t.Fatalf("Format() error = %v", errFormat)
	}

	line := string(formatted)
	for _, want := range []string{
		"plugin_id=sample-provider",
		"plugin_name=Sample Provider",
		"version=0.2.0",
		"active_version=0.1.0",
		"retired_version=0.2.0",
		"path=plugins/windows/amd64/sample-provider-v0.2.0.dll",
		"active_path=plugins/windows/amd64/sample-provider-v0.1.0.dll",
		"retired_path=plugins/windows/amd64/sample-provider-v0.2.0.dll",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("formatted line %q missing %s", line, want)
		}
	}
}

func TestLogFormatterOmitsGenericPathField(t *testing.T) {
	entry := log.NewEntry(log.New())
	entry.Time = time.Date(2026, 6, 25, 20, 20, 0, 0, time.Local)
	entry.Level = log.WarnLevel
	entry.Message = "failed to roll back token"
	entry.Data["path"] = "auths/private-token.json"
	entry.Data["active_path"] = "plugins/windows/amd64/sample-provider-v0.1.0.dll"
	entry.Data["retired_path"] = "plugins/windows/amd64/sample-provider-v0.2.0.dll"

	formatted, errFormat := (&LogFormatter{}).Format(entry)
	if errFormat != nil {
		t.Fatalf("Format() error = %v", errFormat)
	}

	line := string(formatted)
	for _, forbidden := range []string{"path=", "active_path=", "retired_path="} {
		if strings.Contains(line, forbidden) {
			t.Fatalf("formatted line %q contains generic %s field", line, forbidden)
		}
	}
}

// The Freebuff egress diagnostic (freebuff_executor.go, "upstream egress
// selected") is only worth having if the field survives the formatter. It did
// not at first: the value was emitted but missing from logFieldOrder, so the
// deployed line read "… selected provider=freebuff" and the chosen route was
// silently gone — a log that looks like it reports the egress while reporting
// nothing. Pin both halves here: a listed field must print, an unlisted one must
// still be dropped (so nobody "fixes" this by printing every field blindly).
func TestLogFormatterPrintsEgressField(t *testing.T) {
	entry := log.NewEntry(log.New())
	entry.Time = time.Date(2026, 10, 16, 21, 41, 0, 0, time.Local)
	entry.Level = log.DebugLevel
	entry.Message = "freebuff executor: upstream egress selected"
	entry.Data["provider"] = "freebuff"
	entry.Data["egress"] = "global-proxy"
	entry.Data["proxy_set"] = true
	entry.Data["not_a_listed_field"] = "must-not-print"

	formatted, errFormat := (&LogFormatter{}).Format(entry)
	if errFormat != nil {
		t.Fatalf("Format() error = %v", errFormat)
	}

	line := string(formatted)
	if !strings.Contains(line, "egress=global-proxy") {
		t.Fatalf("formatted line %q dropped the egress field", line)
	}
	if !strings.Contains(line, "proxy_set=true") {
		t.Fatalf("formatted line %q dropped the proxy_set field", line)
	}
	if strings.Contains(line, "not_a_listed_field") {
		t.Fatalf("formatted line %q printed an unlisted field", line)
	}
}

// The Freebuff guard is the layer that decides whether a credential is cooled
// down, paused or disabled, so its warnings are the only record of why a call
// was held back. The egress pause was added with a "guard" discriminator that
// was missing from logFieldOrder: the warning fired four times in production and
// every one of them rendered without the field that says which guard spoke.
func TestLogFormatterPrintsGuardField(t *testing.T) {
	entry := log.NewEntry(log.New())
	entry.Time = time.Date(2026, 10, 16, 17, 32, 1, 0, time.Local)
	entry.Level = log.WarnLevel
	entry.Message = "freebuff guard: the egress IP is full, every upstream call is paused"
	entry.Data["provider"] = "freebuff"
	entry.Data["guard"] = "egress"
	entry.Data["reason"] = "ip_capped"
	entry.Data["active_users_for_ip"] = 13
	entry.Data["ip_limit"] = 12
	entry.Data["not_a_listed_field"] = "must-not-print"

	formatted, errFormat := (&LogFormatter{}).Format(entry)
	if errFormat != nil {
		t.Fatalf("Format() error = %v", errFormat)
	}

	line := string(formatted)
	for _, want := range []string{
		"guard=egress",
		`reason="ip_capped"`,
		"active_users_for_ip=13",
		"ip_limit=12",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("formatted line %q missing %s", line, want)
		}
	}
	if strings.Contains(line, "not_a_listed_field") {
		t.Fatalf("formatted line %q printed an unlisted field", line)
	}
}

// TestFreebuffLogFieldsAreRenderable is the regression guard for the silent drop
// above. LogFormatter renders only the names in logFieldOrder, so a Freebuff log
// that grows a new field keeps compiling and keeps printing nothing for it. The
// check is source level on purpose: it reads the guard's own call sites, so it
// cannot drift away from what the code actually logs.
func TestFreebuffLogFieldsAreRenderable(t *testing.T) {
	allowed := make(map[string]struct{}, len(logFieldOrder))
	for _, name := range logFieldOrder {
		allowed[name] = struct{}{}
	}

	paths, errGlob := filepath.Glob(filepath.Join("..", "runtime", "executor", "freebuff_*.go"))
	if errGlob != nil {
		t.Fatalf("glob Freebuff sources: %v", errGlob)
	}
	found := map[string]string{}
	scanned := 0
	fields := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, errParse := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if errParse != nil {
			t.Fatalf("parse %s: %v", path, errParse)
		}
		scanned++
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.CompositeLit)
			if !ok {
				return true
			}
			selector, ok := literal.Type.(*ast.SelectorExpr)
			if !ok || selector.Sel.Name != "Fields" {
				return true
			}
			for _, element := range literal.Elts {
				kv, ok := element.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.BasicLit)
				if !ok || key.Kind != token.STRING {
					continue
				}
				name, errUnquote := strconv.Unquote(key.Value)
				if errUnquote != nil {
					continue
				}
				fields++
				if _, seen := found[name]; !seen {
					found[name] = filepath.Base(path)
				}
			}
			return true
		})
	}
	if scanned == 0 || fields == 0 {
		t.Fatalf("scanned %d files and %d fields; a scan that finds nothing cannot prove anything", scanned, fields)
	}
	// Reverse control on the scanner itself: if the walk stops understanding the
	// call sites, this fails instead of silently reporting success.
	if _, ok := found["guard"]; !ok {
		t.Fatalf("the scan did not see the guard field at all (%d names found), so its verdict is worthless", len(found))
	}
	for name, where := range found {
		if _, ok := allowed[name]; !ok {
			t.Errorf("field %q (%s) is missing from logFieldOrder, so LogFormatter drops it from the line", name, where)
		}
	}
}
