package caddysnake

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestContainsPlaceholder(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"/home/user/{host.labels.0}", true},
		{"{host.labels.2}_app:app", true},
		{"/var/www/{host}", true},
		{"/home/user/static", false},
		{"main:app", false},
		{"", false},
		{"{", false},
		{"}", false},
		{"{}", true},
		{"no-braces-here", false},
	}
	for _, tt := range tests {
		got := containsPlaceholder(tt.input)
		if got != tt.expected {
			t.Errorf("containsPlaceholder(%q) = %v, want %v", tt.input, got, tt.expected)
		}
	}
}

func TestValidateResolvedValues(t *testing.T) {
	tempDir := t.TempDir()
	tempVenv := t.TempDir()
	doubleDotDir := filepath.Join(tempDir, "my..app")
	if err := os.MkdirAll(doubleDotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		module  string
		dir     string
		venv    string
		wantErr bool
	}{
		{"valid module only", "main:app", "", "", false},
		{"valid absolute dir and venv", "main:app", tempDir, tempVenv, false},
		{"valid relative dir", "main:app", tempDir, "", false},
		{"valid dotted module", "pkg.sub:app", tempDir, "", false},
		{"invalid module shell injection", "main:app; rm -rf /", "", "", true},
		{"invalid module missing attr", "main", "", "", true},
		{"dir traversal", "main:app", "/srv/apps/../../etc", "", true},
		{"dir traversal relative", "main:app", "../secrets", "", true},
		{"dir traversal backslash", "main:app", `apps\..\..\secrets`, "", true},
		{"venv traversal", "main:app", tempDir, "/srv/venvs/../../etc", true},
		{"dot-prefixed dir allowed", "main:app", tempDir, "", false},
		{"double-dot in name allowed", "main:app", doubleDotDir, "", false},
		{"missing dir", "main:app", filepath.Join(tempDir, "does-not-exist"), "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateResolvedValues(tt.module, tt.dir, tt.venv)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateResolvedValues(%q, %q, %q) error = %v, wantErr %v",
					tt.module, tt.dir, tt.venv, err, tt.wantErr)
			}
		})
	}
}

func TestDynamicAppResolveWithoutReplacer(t *testing.T) {
	d, _ := NewDynamicApp("main:app", "/home/{host.labels.0}", "/venvs/{host.labels.0}", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return nil, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	r := &http.Request{}
	r = r.WithContext(context.Background())

	key, module, dir, venv, _, _ := d.resolve(r)

	if module != "main:app" {
		t.Errorf("expected module 'main:app', got %q", module)
	}
	if dir != "/home/{host.labels.0}" {
		t.Errorf("expected dir '/home/{host.labels.0}', got %q", dir)
	}
	if venv != "/venvs/{host.labels.0}" {
		t.Errorf("expected venv '/venvs/{host.labels.0}', got %q", venv)
	}
	expectedKey := dynamicAppCacheKey("main:app", "/home/{host.labels.0}", "/venvs/{host.labels.0}", nil, nil)
	if key != expectedKey {
		t.Errorf("expected key %q, got %q", expectedKey, key)
	}
}

func TestDynamicAppGetOrCreate(t *testing.T) {
	var createCount int
	mockApp := &mockAppServer{}
	dir := mkdirDynamicTestDir(t, "test")
	other := mkdirDynamicTestDir(t, "other")

	d, _ := NewDynamicApp("main:app", dir, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			createCount++
			return mockApp, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	app1, err := d.getOrCreateApp("key1", "main:app", dir, "", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if app1 != mockApp {
		t.Error("expected mockApp to be returned")
	}
	if createCount != 1 {
		t.Errorf("expected factory to be called once, got %d", createCount)
	}

	app2, err := d.getOrCreateApp("key1", "main:app", dir, "", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if app2 != mockApp {
		t.Error("expected same cached mockApp")
	}
	if createCount != 1 {
		t.Errorf("expected factory to still be called once, got %d", createCount)
	}

	_, err = d.getOrCreateApp("key2", "main:app", other, "", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if createCount != 2 {
		t.Errorf("expected factory to be called twice, got %d", createCount)
	}
}

func TestPathWithinDir(t *testing.T) {
	root := filepath.Join(string(os.PathSeparator), "srv", "apps", "foo")
	tests := []struct {
		name string
		path string
		want bool
	}{
		{"direct child", filepath.Join(root, "app.py"), true},
		{"nested child", filepath.Join(root, "pkg", "app.py"), true},
		{"directory itself", root, true},
		{"sibling prefix", filepath.Join(string(os.PathSeparator), "srv", "apps", "foobar", "app.py"), false},
		{"parent", filepath.Join(string(os.PathSeparator), "srv", "apps", "app.py"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pathWithinDir(tt.path, root); got != tt.want {
				t.Errorf("pathWithinDir(%q, %q) = %v, want %v", tt.path, root, got, tt.want)
			}
		})
	}
}

func TestDynamicAppHandleRequest_ReleasesInUseOnPanic(t *testing.T) {
	dir := mkdirDynamicTestDir(t, "panic")
	d, err := NewDynamicApp("main:app", dir, "", nil, nil,
		func(module, resolvedDir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return &mockAppServer{
				onHandleRequest: func(w http.ResponseWriter, r *http.Request) error {
					panic("boom")
				},
			}, nil
		},
		zap.NewNop(),
		false,
		nil,
		DynamicAppLimits{MaxApps: 1, MaxConcurrency: 4, FailureTTL: time.Second},
	)
	if err != nil {
		t.Fatalf("NewDynamicApp: %v", err)
	}
	defer d.Cleanup()

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from HandleRequest")
			}
		}()
		_ = d.HandleRequest(
			&mockResponseWriter{headers: make(http.Header)},
			(&http.Request{}).WithContext(context.Background()),
		)
	}()

	d.mu.RLock()
	remaining := len(d.inUse)
	d.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected inUse cleared after panic, got %d entries: %v", remaining, d.inUse)
	}
}

func TestDynamicAppCleanup(t *testing.T) {
	var cleanupCount int
	dirA := mkdirDynamicTestDir(t, "a")
	dirB := mkdirDynamicTestDir(t, "b")
	d, _ := NewDynamicApp("main:app", dirA, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return &mockAppServer{onCleanup: func() { cleanupCount++ }}, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	_, _ = d.getOrCreateApp("key1", "main:app", dirA, "", nil, nil)
	_, _ = d.getOrCreateApp("key2", "main:app", dirB, "", nil, nil)

	err := d.Cleanup()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cleanupCount != 2 {
		t.Errorf("expected 2 cleanups, got %d", cleanupCount)
	}

	d.mu.RLock()
	remaining := len(d.apps)
	d.mu.RUnlock()
	if remaining != 0 {
		t.Errorf("expected 0 apps after cleanup, got %d", remaining)
	}
}

// mockAppServer is a simple mock implementing AppServer for testing.
type mockAppServer struct {
	onCleanup       func()
	cleanupErr      error
	onHandleRequest func(w http.ResponseWriter, r *http.Request) error
}

func (m *mockAppServer) HandleRequest(w http.ResponseWriter, r *http.Request) error {
	if m.onHandleRequest != nil {
		return m.onHandleRequest(w, r)
	}
	return nil
}

func (m *mockAppServer) Cleanup() error {
	if m.onCleanup != nil {
		m.onCleanup()
	}
	return m.cleanupErr
}

func mkdirDynamicTestDir(t *testing.T, elem ...string) string {
	t.Helper()
	p := filepath.Join(append([]string{t.TempDir()}, elem...)...)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func TestValidateResolvedWorkingDirectory(t *testing.T) {
	tempDir := t.TempDir()

	if err := validateResolvedValues("main:app", tempDir, ""); err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}

	nonExistent := tempDir + "-doesnotexist"
	err := validateResolvedValues("main:app", nonExistent, "")
	if err == nil || !strings.Contains(err.Error(), "working directory does not exist") {
		t.Errorf("expected error for non-existent directory, got: %v", err)
	}

	filePath := filepath.Join(tempDir, "afile.txt")
	os.WriteFile(filePath, []byte("test"), 0644)
	err = validateResolvedValues("main:app", filePath, "")
	if err == nil || !strings.Contains(err.Error(), "working directory is not a directory") {
		t.Errorf("expected error for file, got: %v", err)
	}
}

// ====================== UnmarshalCaddyfile Tests ======================

func TestUnmarshalCaddyfile_ShorthandWsgi(t *testing.T) {
	input := `python main:app`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cs.ModuleWsgi != "main:app" {
		t.Errorf("expected ModuleWsgi 'main:app', got %q", cs.ModuleWsgi)
	}
}

func TestUnmarshalCaddyfile_BlockAllOptions(t *testing.T) {
	input := `python {
		module_wsgi main:app
		working_dir /tmp
		venv /tmp/venv
		workers 4
		max_dynamic_apps 12
		start_timeout 180s
		request_body {
			max_size 2MiB
		}
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cs.ModuleWsgi != "main:app" {
		t.Errorf("expected ModuleWsgi 'main:app', got %q", cs.ModuleWsgi)
	}
	if cs.WorkingDir != "/tmp" {
		t.Errorf("expected WorkingDir '/tmp', got %q", cs.WorkingDir)
	}
	if cs.VenvPath != "/tmp/venv" {
		t.Errorf("expected VenvPath '/tmp/venv', got %q", cs.VenvPath)
	}
	if cs.Workers != "4" {
		t.Errorf("expected Workers '4', got %q", cs.Workers)
	}
	if cs.MaxDynamicApps != "12" {
		t.Errorf("expected MaxDynamicApps '12', got %q", cs.MaxDynamicApps)
	}
	if cs.StartTimeout != "180s" {
		t.Errorf("expected StartTimeout '180s', got %q", cs.StartTimeout)
	}
	if cs.RequestBodyMaxSize != "2MiB" {
		t.Errorf("expected RequestBodyMaxSize '2MiB', got %q", cs.RequestBodyMaxSize)
	}
	if err := cs.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cs.requestBodyMaxBytes != 2*1024*1024 {
		t.Errorf("expected requestBodyMaxBytes %d, got %d", 2*1024*1024, cs.requestBodyMaxBytes)
	}
}

func TestParseCLIEnvVars(t *testing.T) {
	got, err := parseCLIEnvVars([]string{"FOO=bar", "BAZ=qu=ux"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got["FOO"] != "bar" || got["BAZ"] != "qu=ux" {
		t.Fatalf("unexpected map: %#v", got)
	}
	if _, err := parseCLIEnvVars([]string{"NOEQUALS"}); err == nil {
		t.Fatal("expected error for missing '='")
	}
	if _, err := parseCLIEnvVars([]string{"CADDYSNAKE_X=1"}); err == nil {
		t.Fatal("expected error for reserved name")
	}
}

func TestParseStartTimeout(t *testing.T) {
	d, err := parseStartTimeout("")
	if err != nil || d != DefaultStartTimeout {
		t.Fatalf("empty: got %v, %v; want %v, nil", d, err, DefaultStartTimeout)
	}
	for _, indefinite := range []string{"-1", "forever", "none", "inf", "indefinite", "FOREVER"} {
		d, err = parseStartTimeout(indefinite)
		if err != nil || d != -1 {
			t.Fatalf("%q: got %v, %v; want -1, nil", indefinite, d, err)
		}
	}
	d, err = parseStartTimeout("90s")
	if err != nil || d != 90*time.Second {
		t.Fatalf("90s: got %v, %v; want 90s, nil", d, err)
	}
	if _, err := parseStartTimeout("0"); err == nil {
		t.Fatal("expected error for 0")
	}
	if _, err := parseStartTimeout("0s"); err == nil {
		t.Fatal("expected error for 0s")
	}
	if _, err := parseStartTimeout("nope"); err == nil {
		t.Fatal("expected error for invalid duration")
	}
}

func TestParseRequestBodyMaxSize(t *testing.T) {
	n, err := parseRequestBodyMaxSize("")
	if err != nil || n != 0 {
		t.Fatalf("empty: got %d, %v; want 0, nil", n, err)
	}
	n, err = parseRequestBodyMaxSize("1KiB")
	if err != nil || n != 1024 {
		t.Fatalf("1KiB: got %d, %v; want 1024, nil", n, err)
	}
	n, err = parseRequestBodyMaxSize("1KB")
	if err != nil || n != 1000 {
		t.Fatalf("1KB: got %d, %v; want 1000, nil", n, err)
	}
	n, err = parseRequestBodyMaxSize("2MiB")
	if err != nil || n != 2*1024*1024 {
		t.Fatalf("2MiB: got %d, %v; want %d, nil", n, err, 2*1024*1024)
	}
	if _, err := parseRequestBodyMaxSize("0"); err == nil {
		t.Fatal("expected error for 0")
	}
	if _, err := parseRequestBodyMaxSize("nope"); err == nil {
		t.Fatal("expected error for invalid size")
	}
}

func TestLimitRequestBody(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(bytes.Repeat([]byte("a"), 40)))
	req.ContentLength = 40
	if err := limitRequestBody(rec, req, 50); err != nil {
		t.Fatalf("under limit: %v", err)
	}
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read under limit: %v", err)
	}
	if len(got) != 40 {
		t.Fatalf("read %d bytes, want 40", len(got))
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(bytes.Repeat([]byte("a"), 100)))
	req.ContentLength = 100
	err = limitRequestBody(rec, req, 50)
	if err == nil {
		t.Fatal("expected 413 for Content-Length over limit")
	}
	var he caddyhttp.HandlerError
	if !errors.As(err, &he) || he.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected HandlerError 413, got %v", err)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(bytes.Repeat([]byte("x"), 100)))
	req.ContentLength = -1
	if err := limitRequestBody(rec, req, 50); err != nil {
		t.Fatalf("chunked wrap: %v", err)
	}
	_, err = io.ReadAll(req.Body)
	if !isRequestBodyTooLarge(err) {
		t.Fatalf("chunked over limit: got %v", err)
	}
}

func TestUnmarshalCaddyfile_RequestBodyShorthand(t *testing.T) {
	input := `python {
		module_asgi main:app
		request_body 1KiB
		workers 2
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	if err := cs.UnmarshalCaddyfile(d); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cs.RequestBodyMaxSize != "1KiB" {
		t.Fatalf("expected RequestBodyMaxSize '1KiB', got %q", cs.RequestBodyMaxSize)
	}
	if cs.Workers != "2" {
		t.Fatalf("expected Workers '2' after shorthand request_body, got %q", cs.Workers)
	}
}

func TestUnmarshalCaddyfile_RequestBodyInvalid(t *testing.T) {
	input := `python {
		module_asgi main:app
		request_body nope
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	if err := cs.UnmarshalCaddyfile(d); err == nil {
		t.Fatal("expected error for invalid request_body size")
	}
}

func TestUnmarshalCaddyfile_RequestBodyMissingMaxSize(t *testing.T) {
	input := `python {
		module_asgi main:app
		request_body {
		}
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	if err := cs.UnmarshalCaddyfile(d); err == nil {
		t.Fatal("expected error for request_body without max_size")
	}
}

func TestUnmarshalCaddyfile_RequestBodyUnknownSubdirective(t *testing.T) {
	input := `python {
		module_asgi main:app
		request_body {
			max_size 1KiB
			read_timeout 5s
		}
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	if err := cs.UnmarshalCaddyfile(d); err == nil {
		t.Fatal("expected error for unknown request_body subdirective")
	}
}

func TestValidate_RequestBodyMaxSize(t *testing.T) {
	m := &CaddySnake{ModuleAsgi: "main:app", RequestBodyMaxSize: "1KiB"}
	if err := m.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m.requestBodyMaxBytes != 1024 {
		t.Fatalf("expected requestBodyMaxBytes 1024, got %d", m.requestBodyMaxBytes)
	}
	m.RequestBodyMaxSize = "nope"
	if err := m.Validate(); err == nil {
		t.Fatal("expected error for invalid request_body_max_size")
	}
}

func TestUnmarshalCaddyfile_StartTimeoutIndefinite(t *testing.T) {
	input := `python {
		module_wsgi main:app
		start_timeout -1
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	if err := cs.UnmarshalCaddyfile(d); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cs.StartTimeout != "-1" {
		t.Fatalf("expected StartTimeout '-1', got %q", cs.StartTimeout)
	}
}

func TestUnmarshalCaddyfile_StartTimeoutInvalid(t *testing.T) {
	input := `python {
		module_wsgi main:app
		start_timeout 0s
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	if err := cs.UnmarshalCaddyfile(d); err == nil {
		t.Fatal("expected error for start_timeout 0s")
	}
}

func TestUnmarshalCaddyfile_BlockAsgiWithLifespan(t *testing.T) {
	input := `python {
		module_asgi main:app
		lifespan on
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cs.ModuleAsgi != "main:app" {
		t.Errorf("expected ModuleAsgi 'main:app', got %q", cs.ModuleAsgi)
	}
	if cs.Lifespan != "on" {
		t.Errorf("expected Lifespan 'on', got %q", cs.Lifespan)
	}
}

func TestUnmarshalCaddyfile_LifespanOff(t *testing.T) {
	input := `python {
		module_asgi main:app
		lifespan off
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cs.Lifespan != "off" {
		t.Errorf("expected Lifespan 'off', got %q", cs.Lifespan)
	}
}

func TestUnmarshalCaddyfile_InvalidLifespan(t *testing.T) {
	input := `python {
		module_asgi main:app
		lifespan maybe
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for invalid lifespan, got nil")
	}
}

func TestUnmarshalCaddyfile_UnknownSubdirective(t *testing.T) {
	input := `python {
		module_wsgi main:app
		unknown_thing value
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for unknown subdirective, got nil")
	}
	if !strings.Contains(err.Error(), "unknown subdirective") {
		t.Errorf("expected 'unknown subdirective' in error, got: %v", err)
	}
}

func TestUnmarshalCaddyfile_TooManyArgs(t *testing.T) {
	input := `python main:app extra_arg`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for too many args, got nil")
	}
}

func TestUnmarshalCaddyfile_DynamicWorkingDir(t *testing.T) {
	input := `python {
		module_wsgi main:app
		working_dir /home/user/{host.labels.2}
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cs.WorkingDir != "/home/user/{host.labels.2}" {
		t.Errorf("expected WorkingDir with placeholder, got %q", cs.WorkingDir)
	}
}

func TestUnmarshalCaddyfile_PythonPath(t *testing.T) {
	input := `python {
		module_wsgi main:app
		python_path /usr/local/bin/python3.12
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cs.PythonPath != "/usr/local/bin/python3.12" {
		t.Errorf("expected PythonPath '/usr/local/bin/python3.12', got %q", cs.PythonPath)
	}
}

// ====================== CaddyModule and Validate Tests ======================

func TestCaddyModule(t *testing.T) {
	info := CaddySnake{}.CaddyModule()
	if info.ID != "http.handlers.python" {
		t.Errorf("expected module ID 'http.handlers.python', got %q", info.ID)
	}
	mod := info.New()
	if _, ok := mod.(*CaddySnake); !ok {
		t.Error("expected New() to return *CaddySnake")
	}
}

func TestValidate(t *testing.T) {
	cs := &CaddySnake{}
	err := cs.Validate()
	if err == nil {
		t.Fatal("expected error when neither wsgi nor asgi specified")
	}
	if !strings.Contains(err.Error(), "exactly one of module_wsgi, module_asgi, or module_auto is required") {
		t.Errorf("expected module required error, got: %v", err)
	}
}

func TestValidate_WsgiOnly(t *testing.T) {
	cs := &CaddySnake{ModuleWsgi: "main:app"}
	if err := cs.Validate(); err != nil {
		t.Errorf("expected nil error, got: %v", err)
	}
}

func TestValidate_AsgiOnly(t *testing.T) {
	cs := &CaddySnake{ModuleAsgi: "main:app"}
	if err := cs.Validate(); err != nil {
		t.Errorf("expected nil error, got: %v", err)
	}
}

func TestValidate_WsgiGeventRuntime(t *testing.T) {
	cs := &CaddySnake{ModuleWsgi: "main:app", Runtime: "gevent"}
	if err := cs.Validate(); err != nil {
		t.Errorf("expected wsgi gevent runtime to be valid, got: %v", err)
	}
}

func TestValidate_InvalidRuntimeForAsgi(t *testing.T) {
	cs := &CaddySnake{ModuleAsgi: "main:app", Runtime: "gevent"}
	err := cs.Validate()
	if err == nil {
		t.Fatal("expected error for invalid asgi runtime")
	}
}

func TestEffectivePythonRuntime_LibuvAlias(t *testing.T) {
	if got := effectivePythonRuntime("asgi", "libuv"); got != "uvloop" {
		t.Fatalf("legacy libuv alias: got %q want uvloop", got)
	}
}

func TestValidate_BothModules(t *testing.T) {
	cs := &CaddySnake{ModuleWsgi: "main:app", ModuleAsgi: "main:app"}
	err := cs.Validate()
	if err == nil {
		t.Fatal("expected error when two modules specified")
	}
	if !strings.Contains(err.Error(), "exactly one of") {
		t.Errorf("expected exactly one module error, got: %v", err)
	}
}

func TestValidate_InvalidWorkers(t *testing.T) {
	cs := &CaddySnake{ModuleWsgi: "main:app", Workers: "abc"}
	err := cs.Validate()
	if err == nil {
		t.Fatal("expected error for invalid workers")
	}
}

func TestValidate_NegativeWorkers(t *testing.T) {
	cs := &CaddySnake{ModuleWsgi: "main:app", Workers: "-1"}
	err := cs.Validate()
	if err == nil {
		t.Fatal("expected error for negative workers")
	}
}

func TestValidate_InvalidMaxDynamicApps(t *testing.T) {
	for _, value := range []string{"abc", "-1", "0"} {
		cs := &CaddySnake{ModuleWsgi: "main:app", MaxDynamicApps: value}
		if err := cs.Validate(); err == nil {
			t.Fatalf("expected error for max_dynamic_apps %q", value)
		}
	}
}

func TestValidate_WorkersTooLarge(t *testing.T) {
	cs := &CaddySnake{ModuleWsgi: "main:app", Workers: "100000"}
	err := cs.Validate()
	if err == nil || !strings.Contains(err.Error(), "maximum") {
		t.Fatalf("expected workers maximum error, got %v", err)
	}
}

func TestValidate_InvalidLifespan(t *testing.T) {
	cs := &CaddySnake{ModuleWsgi: "main:app", Lifespan: "maybe"}
	err := cs.Validate()
	if err == nil {
		t.Fatal("expected error for invalid lifespan")
	}
}

// ====================== Provision Tests ======================

func TestProvision_NoModule(t *testing.T) {
	cfg := &caddy.Config{Admin: &caddy.AdminConfig{Disabled: true}}
	ctx, err := caddy.ProvisionContext(cfg)
	if err != nil {
		t.Fatalf("ProvisionContext: %v", err)
	}

	cs := &CaddySnake{} // no module set
	err = cs.Provision(ctx)
	if err == nil {
		t.Fatal("expected error when neither wsgi nor asgi specified")
	}
	if !strings.Contains(err.Error(), "wsgi, asgi, or auto") {
		t.Errorf("expected module error in error, got: %v", err)
	}
}

func TestProvision_DynamicWSGI(t *testing.T) {
	cfg := &caddy.Config{Admin: &caddy.AdminConfig{Disabled: true}}
	ctx, err := caddy.ProvisionContext(cfg)
	if err != nil {
		t.Fatalf("ProvisionContext: %v", err)
	}

	cs := &CaddySnake{
		ModuleWsgi: "main:app",
		WorkingDir: "/home/{host.labels.0}", // placeholder triggers dynamic
		Lifespan:   "on",                    // triggers "lifespan ignored in WSGI" warning
	}
	err = cs.Provision(ctx)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if cs.app == nil {
		t.Fatal("expected app to be set")
	}
	if _, ok := cs.app.(*DynamicApp); !ok {
		t.Errorf("expected *DynamicApp, got %T", cs.app)
	}
	cs.Cleanup()
}

func TestProvision_DynamicASGI(t *testing.T) {
	cfg := &caddy.Config{Admin: &caddy.AdminConfig{Disabled: true}}
	ctx, err := caddy.ProvisionContext(cfg)
	if err != nil {
		t.Fatalf("ProvisionContext: %v", err)
	}

	cs := &CaddySnake{
		ModuleAsgi: "main:app",
		WorkingDir: "/home/{host.labels.0}",
		Lifespan:   "on",
	}
	err = cs.Provision(ctx)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if _, ok := cs.app.(*DynamicApp); !ok {
		t.Errorf("expected *DynamicApp, got %T", cs.app)
	}
	cs.Cleanup()
}

func TestProvision_WSGI_Success(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	tempDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(minimalWSGIApp), 0644); err != nil {
		t.Fatalf("failed to write app.py: %v", err)
	}
	workDir := filepath.ToSlash(tempDir)

	cfg := &caddy.Config{Admin: &caddy.AdminConfig{Disabled: true}}
	ctx, err := caddy.ProvisionContext(cfg)
	if err != nil {
		t.Fatalf("ProvisionContext: %v", err)
	}

	cs := &CaddySnake{
		ModuleWsgi: "app:app",
		WorkingDir: workDir,
		Workers:    "1",
	}
	err = cs.Provision(ctx)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	defer cs.Cleanup()

	if cs.app == nil {
		t.Fatal("expected app to be set")
	}
	if _, ok := cs.app.(*PythonWorkerGroup); !ok {
		t.Errorf("expected *PythonWorkerGroup, got %T", cs.app)
	}
}

func TestProvision_ASGI_Success(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	tempDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(minimalASGIApp), 0644); err != nil {
		t.Fatalf("failed to write app.py: %v", err)
	}
	workDir := filepath.ToSlash(tempDir)

	cfg := &caddy.Config{Admin: &caddy.AdminConfig{Disabled: true}}
	ctx, err := caddy.ProvisionContext(cfg)
	if err != nil {
		t.Fatalf("ProvisionContext: %v", err)
	}

	cs := &CaddySnake{
		ModuleAsgi: "app:app",
		WorkingDir: workDir,
		Workers:    "1",
	}
	err = cs.Provision(ctx)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	defer cs.Cleanup()

	if cs.app == nil {
		t.Fatal("expected app to be set")
	}
	if _, ok := cs.app.(*PythonWorkerGroup); !ok {
		t.Errorf("expected *PythonWorkerGroup, got %T", cs.app)
	}
}

// ====================== CaddySnake.Cleanup Tests ======================

func TestCaddySnakeCleanup_NilApp(t *testing.T) {
	cs := &CaddySnake{logger: zap.NewNop()}
	err := cs.Cleanup()
	if err != nil {
		t.Errorf("expected nil error for nil app, got: %v", err)
	}
}

func TestCaddySnakeCleanup_WithApp(t *testing.T) {
	var cleaned bool
	cs := &CaddySnake{
		logger: zap.NewNop(),
		app:    &mockAppServer{onCleanup: func() { cleaned = true }},
	}
	err := cs.Cleanup()
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if !cleaned {
		t.Error("expected app.Cleanup to be called")
	}
}

func TestCaddySnakeCleanup_NilReceiver(t *testing.T) {
	var cs *CaddySnake
	err := cs.Cleanup()
	if err != nil {
		t.Errorf("expected nil error for nil receiver, got: %v", err)
	}
}

// ====================== ServeHTTP Tests ======================

type mockNextHandler struct {
	called bool
	err    error
}

func (m *mockNextHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) error {
	m.called = true
	return m.err
}

func TestServeHTTP_Success(t *testing.T) {
	var handled bool
	app := &mockAppServer{
		onHandleRequest: func(w http.ResponseWriter, r *http.Request) error {
			handled = true
			return nil
		},
	}
	cs := CaddySnake{app: app, logger: zap.NewNop()}
	next := &mockNextHandler{}
	w := &mockResponseWriter{headers: make(http.Header)}
	r := &http.Request{}

	err := cs.ServeHTTP(w, r, next)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !handled {
		t.Error("expected app.HandleRequest to be called")
	}
	if next.called {
		t.Error("expected next handler NOT to be called")
	}
}

func TestServeHTTP_AppError(t *testing.T) {
	appErr := errors.New("python error")
	app := &mockAppServer{
		onHandleRequest: func(w http.ResponseWriter, r *http.Request) error {
			return appErr
		},
	}
	cs := CaddySnake{app: app, logger: zap.NewNop()}
	next := &mockNextHandler{}
	w := &mockResponseWriter{headers: make(http.Header)}
	r := &http.Request{}

	err := cs.ServeHTTP(w, r, next)
	if err != appErr {
		t.Errorf("expected app error, got: %v", err)
	}
	if next.called {
		t.Error("next handler should not be called when app returns error")
	}
}

func TestServeHTTP_NextNotCalled(t *testing.T) {
	app := &mockAppServer{}
	cs := CaddySnake{app: app, logger: zap.NewNop()}
	next := &mockNextHandler{err: errors.New("should not be called")}
	w := &mockResponseWriter{headers: make(http.Header)}
	r := &http.Request{}

	err := cs.ServeHTTP(w, r, next)
	if err != nil {
		t.Errorf("expected nil error, got: %v", err)
	}
	if next.called {
		t.Error("next handler should not be called")
	}
}

type mockResponseWriter struct {
	headers    http.Header
	body       string
	statusCode int
}

func (m *mockResponseWriter) Header() http.Header {
	return m.headers
}

func (m *mockResponseWriter) Write(data []byte) (int, error) {
	m.body = string(data)
	return len(data), nil
}

func (m *mockResponseWriter) WriteHeader(statusCode int) {
	m.statusCode = statusCode
}

// ====================== resolvePythonInterpreter Tests ======================

func TestResolvePythonInterpreter_ExplicitPath(t *testing.T) {
	result := resolvePythonInterpreter("/usr/local/bin/python3.12", "/some/venv")
	if result != "/usr/local/bin/python3.12" {
		t.Errorf("expected explicit path, got %q", result)
	}
}

func TestResolvePythonInterpreter_VenvPath(t *testing.T) {
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	os.MkdirAll(binDir, 0755)
	pythonPath := filepath.Join(binDir, "python3")
	os.WriteFile(pythonPath, []byte("#!/bin/sh"), 0755)

	result := resolvePythonInterpreter("", tempDir)
	if result != pythonPath {
		t.Errorf("expected venv python %q, got %q", pythonPath, result)
	}
}

func TestResolvePythonInterpreter_Fallback(t *testing.T) {
	result := resolvePythonInterpreter("", "")
	if result != "python3" {
		t.Errorf("expected 'python3' fallback, got %q", result)
	}
}

func TestResolvePythonInterpreter_VenvFallbackToPython(t *testing.T) {
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	os.MkdirAll(binDir, 0755)
	pythonPath := filepath.Join(binDir, "python")
	os.WriteFile(pythonPath, []byte("#!/bin/sh"), 0755)

	result := resolvePythonInterpreter("", tempDir)
	if result != pythonPath {
		t.Errorf("expected venv python %q, got %q", pythonPath, result)
	}
}

func TestResolvePythonInterpreter_VenvNoPython(t *testing.T) {
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	os.MkdirAll(binDir, 0755)
	// No python3 or python in bin/ - should fall back to "python3"

	result := resolvePythonInterpreter("", tempDir)
	if result != "python3" {
		t.Errorf("expected 'python3' fallback when venv has no python, got %q", result)
	}
}

// ====================== writeCaddysnakePyBundle Tests ======================

func TestWriteCaddysnakePyBundle_CreateTempFails(t *testing.T) {
	orig := os.Getenv("TMPDIR")
	os.Setenv("TMPDIR", "/nonexistent_directory_for_caddysnake_test_xyz")
	defer os.Setenv("TMPDIR", orig)

	_, _, err := writeCaddysnakePyBundle()
	if err == nil {
		t.Error("expected error when TMPDIR points to nonexistent directory")
	}
}

func TestWriteCaddysnakePyBundle(t *testing.T) {
	path, bundleDir, err := writeCaddysnakePyBundle()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer os.RemoveAll(bundleDir)

	if filepath.Base(path) != "worker_main.py" {
		t.Errorf("expected worker script name worker_main.py, got %q", filepath.Base(path))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("file not found: %v", err)
	}
	if info.Size() == 0 {
		t.Error("expected non-empty file")
	}
}

// ====================== DynamicApp Extended Tests ======================

func TestDynamicAppGetOrCreate_FactoryError(t *testing.T) {
	factoryErr := errors.New("import failed")
	calls := 0
	dir := mkdirDynamicTestDir(t, "test")
	d, _ := NewDynamicApp("main:app", dir, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			calls++
			return nil, factoryErr
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	app, err := d.getOrCreateApp("key1", "main:app", dir, "", nil, nil)
	if err != factoryErr {
		t.Errorf("expected factory error, got: %v", err)
	}
	if app != nil {
		t.Error("expected nil app on error")
	}

	d.mu.RLock()
	if len(d.apps) != 0 {
		t.Errorf("expected 0 apps after factory error, got %d", len(d.apps))
	}
	if len(d.failed) != 1 {
		t.Errorf("expected 1 failed cache entry, got %d", len(d.failed))
	}
	d.mu.RUnlock()

	// Negative cache: second call must not re-invoke the factory.
	app, err = d.getOrCreateApp("key1", "main:app", dir, "", nil, nil)
	if err != factoryErr {
		t.Errorf("expected cached factory error, got: %v", err)
	}
	if app != nil {
		t.Error("expected nil app on cached error")
	}
	if calls != 1 {
		t.Errorf("expected factory called once, got %d", calls)
	}
}

func TestDynamicAppCleanup_WithErrors(t *testing.T) {
	cleanupErr := errors.New("cleanup failed")
	dirA := mkdirDynamicTestDir(t, "a")
	dirB := mkdirDynamicTestDir(t, "b")
	d, _ := NewDynamicApp("main:app", dirA, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return &mockAppServer{cleanupErr: cleanupErr}, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	_, _ = d.getOrCreateApp("key1", "main:app", dirA, "", nil, nil)
	_, _ = d.getOrCreateApp("key2", "main:app", dirB, "", nil, nil)

	err := d.Cleanup()
	if err == nil {
		t.Fatal("expected error from cleanup, got nil")
	}
	if !strings.Contains(err.Error(), "cleanup failed") {
		t.Errorf("expected 'cleanup failed' in error, got: %v", err)
	}
}

func TestDynamicAppHandleRequest(t *testing.T) {
	var handledModule, handledDir string
	mockApp := &mockAppServer{
		onHandleRequest: func(w http.ResponseWriter, r *http.Request) error {
			w.WriteHeader(200)
			return nil
		},
	}
	dir := mkdirDynamicTestDir(t, "test")
	d, _ := NewDynamicApp("main:app", dir, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			handledModule = module
			handledDir = dir
			return mockApp, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	w := &mockResponseWriter{headers: make(http.Header)}
	r := &http.Request{}
	r = r.WithContext(context.Background())

	err := d.HandleRequest(w, r)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if handledModule != "main:app" {
		t.Errorf("expected module 'main:app', got %q", handledModule)
	}
	// The worker is started from where the path really points (see pinPath).
	if handledDir != pinPath(dir) {
		t.Errorf("expected dir %q, got %q", pinPath(dir), handledDir)
	}
}

func TestDynamicAppHandleRequest_FactoryError(t *testing.T) {
	factoryErr := errors.New("import failed")
	dir := mkdirDynamicTestDir(t, "test")
	d, _ := NewDynamicApp("main:app", dir, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return nil, factoryErr
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	w := &mockResponseWriter{headers: make(http.Header)}
	r := &http.Request{}
	r = r.WithContext(context.Background())

	err := d.HandleRequest(w, r)
	if err != factoryErr {
		t.Errorf("expected factory error, got: %v", err)
	}
}

func TestDynamicAppHandleRequest_AutoreloadFactoryError_TerminatesWhenExitFuncSet(t *testing.T) {
	factoryErr := errors.New("app deleted")
	var exitCode int
	exitCalled := make(chan struct{})
	exitFunc := func(code int) {
		exitCode = code
		close(exitCalled)
	}

	dir := mkdirDynamicTestDir(t, "test")
	d, _ := NewDynamicApp("main:app", dir, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return nil, factoryErr
		},
		zap.NewNop(),
		true, // autoreload
		exitFunc, defaultDynamicAppLimits(),
	)
	defer d.Cleanup()

	w := &mockResponseWriter{headers: make(http.Header)}
	r := &http.Request{}
	r = r.WithContext(context.Background())

	_ = d.HandleRequest(w, r)

	select {
	case <-exitCalled:
		if exitCode != 1 {
			t.Errorf("expected exit code 1, got %d", exitCode)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("exitOnReloadFailure was not called when autoreload enabled and factory failed")
	}
}

func TestDynamicAppResolveWithReplacer(t *testing.T) {
	d, _ := NewDynamicApp("main:app", "/home/{custom.host}", "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return nil, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	repl := caddy.NewReplacer()
	repl.Set("custom.host", "sub1.example.com")
	ctx := context.WithValue(context.Background(), caddy.ReplacerCtxKey, repl)
	r := &http.Request{}
	r = r.WithContext(ctx)

	key, module, dir, venv, _, _ := d.resolve(r)
	if module != "main:app" {
		t.Errorf("expected module 'main:app', got %q", module)
	}
	if dir != "/home/sub1.example.com" {
		t.Errorf("expected dir '/home/sub1.example.com', got %q", dir)
	}
	if venv != "" {
		t.Errorf("expected empty venv, got %q", venv)
	}
	expectedKey := dynamicAppCacheKey("main:app", "/home/sub1.example.com", "", nil, nil)
	if key != expectedKey {
		t.Errorf("expected key %q, got %q", expectedKey, key)
	}
}

func TestDynamicAppResolveMultiplePlaceholders(t *testing.T) {
	d, _ := NewDynamicApp("{custom.module}:app", "/home/{custom.host}", "/venvs/{custom.host}", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return nil, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	repl := caddy.NewReplacer()
	repl.Set("custom.module", "mymod")
	repl.Set("custom.host", "tenant1")
	ctx := context.WithValue(context.Background(), caddy.ReplacerCtxKey, repl)
	r := &http.Request{}
	r = r.WithContext(ctx)

	key, module, dir, venv, _, _ := d.resolve(r)
	if module != "mymod:app" {
		t.Errorf("expected module 'mymod:app', got %q", module)
	}
	if dir != "/home/tenant1" {
		t.Errorf("expected dir '/home/tenant1', got %q", dir)
	}
	if venv != "/venvs/tenant1" {
		t.Errorf("expected venv '/venvs/tenant1', got %q", venv)
	}
	expectedKey := dynamicAppCacheKey("mymod:app", "/home/tenant1", "/venvs/tenant1", nil, nil)
	if key != expectedKey {
		t.Errorf("expected key %q, got %q", expectedKey, key)
	}
}

func TestDynamicAppConcurrentAccess(t *testing.T) {
	var mu sync.Mutex
	createCount := 0
	dir := mkdirDynamicTestDir(t, "test")
	d, _ := NewDynamicApp("main:app", dir, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			mu.Lock()
			createCount++
			mu.Unlock()
			return &mockAppServer{}, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	const goroutines = 50
	errs := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			r := &http.Request{}
			r = r.WithContext(context.Background())
			w := &mockResponseWriter{headers: make(http.Header)}
			errs <- d.HandleRequest(w, r)
		}()
	}

	for i := 0; i < goroutines; i++ {
		if err := <-errs; err != nil {
			t.Errorf("goroutine returned error: %v", err)
		}
	}

	mu.Lock()
	if createCount != 1 {
		t.Errorf("expected factory to be called once (same key for all), got %d", createCount)
	}
	mu.Unlock()
}

func TestDynamicAppConcurrentDifferentKeys(t *testing.T) {
	var mu sync.Mutex
	createdKeys := make(map[string]bool)
	d, _ := NewDynamicApp("main:app", "", "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			mu.Lock()
			createdKeys[module+"|"+dir+"|"+venv] = true
			mu.Unlock()
			return &mockAppServer{}, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	const goroutines = 10
	errs := make(chan error, goroutines)
	dirs := make([]string, goroutines)
	for i := 0; i < goroutines; i++ {
		dirs[i] = mkdirDynamicTestDir(t, fmt.Sprintf("dir%d", i))
	}
	for i := 0; i < goroutines; i++ {
		key := fmt.Sprintf("key%d", i)
		dirPath := dirs[i]
		go func(k, dirPath string) {
			_, err := d.getOrCreateApp(k, "main:app", dirPath, "", nil, nil)
			errs <- err
		}(key, dirPath)
	}

	for i := 0; i < goroutines; i++ {
		if err := <-errs; err != nil {
			t.Errorf("goroutine returned error: %v", err)
		}
	}

	mu.Lock()
	if len(createdKeys) != goroutines {
		t.Errorf("expected %d unique apps created, got %d", goroutines, len(createdKeys))
	}
	mu.Unlock()

	d.mu.RLock()
	if len(d.apps) != goroutines {
		t.Errorf("expected %d apps in map, got %d", goroutines, len(d.apps))
	}
	d.mu.RUnlock()
}

func TestDynamicAppEvictsLRUWhenAtCapacity(t *testing.T) {
	var cleaned atomic.Int32
	d, _ := NewDynamicApp("main:app", "", "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return &mockAppServer{
				onCleanup: func() { cleaned.Add(1) },
			}, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)
	d.maxApps = 2
	d.idleTTL = time.Hour
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return base }

	dirA := mkdirDynamicTestDir(t, "a")
	dirB := mkdirDynamicTestDir(t, "b")
	dirC := mkdirDynamicTestDir(t, "c")

	if _, err := d.getOrCreateApp("a", "main:app", dirA, "", nil, nil); err != nil {
		t.Fatalf("create a: %v", err)
	}
	d.now = func() time.Time { return base.Add(time.Minute) }
	if _, err := d.getOrCreateApp("b", "main:app", dirB, "", nil, nil); err != nil {
		t.Fatalf("create b: %v", err)
	}
	d.now = func() time.Time { return base.Add(2 * time.Minute) }
	if _, err := d.getOrCreateApp("c", "main:app", dirC, "", nil, nil); err != nil {
		t.Fatalf("create c: %v", err)
	}

	d.mu.RLock()
	_, hasA := d.apps["a"]
	_, hasB := d.apps["b"]
	_, hasC := d.apps["c"]
	n := len(d.apps)
	d.mu.RUnlock()
	if n != 2 {
		t.Fatalf("expected 2 apps cached, got %d", n)
	}
	if hasA {
		t.Fatal("expected LRU key a to be evicted")
	}
	if !hasB || !hasC {
		t.Fatalf("expected b and c to remain (hasB=%v hasC=%v)", hasB, hasC)
	}
}

func TestDynamicAppExpiresIdleApps(t *testing.T) {
	d, _ := NewDynamicApp("main:app", "", "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return &mockAppServer{}, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)
	d.maxApps = 10
	d.idleTTL = 5 * time.Minute
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return base }

	oldDir := mkdirDynamicTestDir(t, "old")
	newDir := mkdirDynamicTestDir(t, "new")

	if _, err := d.getOrCreateApp("old", "main:app", oldDir, "", nil, nil); err != nil {
		t.Fatalf("create old: %v", err)
	}
	d.now = func() time.Time { return base.Add(10 * time.Minute) }
	if _, err := d.getOrCreateApp("new", "main:app", newDir, "", nil, nil); err != nil {
		t.Fatalf("create new: %v", err)
	}

	d.mu.RLock()
	_, hasOld := d.apps["old"]
	_, hasNew := d.apps["new"]
	d.mu.RUnlock()
	if hasOld {
		t.Fatal("expected idle app to be expired")
	}
	if !hasNew {
		t.Fatal("expected new app to be present")
	}
}

func TestAcquireCaddysnakePyBundleShared(t *testing.T) {
	sharedBundleMu.Lock()
	beforeRefs := 0
	if sharedBundle != nil {
		beforeRefs = sharedBundle.refs
	}
	sharedBundleMu.Unlock()

	p1, d1, err := acquireCaddysnakePyBundle()
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	p2, d2, err := acquireCaddysnakePyBundle()
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	if p1 != p2 || d1 != d2 {
		t.Fatalf("expected shared bundle paths, got %q/%q vs %q/%q", p1, d1, p2, d2)
	}

	sharedBundleMu.Lock()
	midRefs := 0
	if sharedBundle != nil {
		midRefs = sharedBundle.refs
	}
	sharedBundleMu.Unlock()
	if midRefs != beforeRefs+2 {
		t.Fatalf("expected refs %d after two acquires, got %d", beforeRefs+2, midRefs)
	}

	releaseCaddysnakePyBundle()
	if _, err := os.Stat(p1); err != nil {
		t.Fatalf("bundle should remain after first release: %v", err)
	}
	releaseCaddysnakePyBundle()

	sharedBundleMu.Lock()
	afterRefs := 0
	alive := sharedBundle != nil
	if alive {
		afterRefs = sharedBundle.refs
	}
	sharedBundleMu.Unlock()
	if afterRefs != beforeRefs {
		t.Fatalf("expected refs restored to %d, got %d (alive=%v)", beforeRefs, afterRefs, alive)
	}
	if beforeRefs == 0 {
		if _, err := os.Stat(p1); !os.IsNotExist(err) {
			t.Fatalf("expected bundle removed after final release, err=%v", err)
		}
	}
}

// ====================== Additional Tests ======================

func TestUnmarshalCaddyfile_ModuleAsgiMissingArg(t *testing.T) {
	input := `python {
		module_asgi
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for missing module_asgi argument")
	}
}

func TestUnmarshalCaddyfile_ModuleWsgiMissingArg(t *testing.T) {
	input := `python {
		module_wsgi
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for missing module_wsgi argument")
	}
}

func TestUnmarshalCaddyfile_WorkingDirMissingArg(t *testing.T) {
	input := `python {
		module_wsgi main:app
		working_dir
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for missing working_dir argument")
	}
}

func TestUnmarshalCaddyfile_VenvMissingArg(t *testing.T) {
	input := `python {
		module_wsgi main:app
		venv
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for missing venv argument")
	}
}

func TestUnmarshalCaddyfile_WorkersMissingArg(t *testing.T) {
	input := `python {
		module_wsgi main:app
		workers
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for missing workers argument")
	}
}

func TestUnmarshalCaddyfile_LifespanMissingArg(t *testing.T) {
	input := `python {
		module_asgi main:app
		lifespan
	}`
	d := caddyfile.NewTestDispenser(input)
	var cs CaddySnake
	err := cs.UnmarshalCaddyfile(d)
	if err == nil {
		t.Fatal("expected error for missing lifespan argument")
	}
}

func TestDynamicAppGetOrCreate_DoubleCheckPath(t *testing.T) {
	factoryCalls := int32(0)
	mockApp := &mockAppServer{}
	dir := mkdirDynamicTestDir(t, "test")

	d, _ := NewDynamicApp("main:app", dir, "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			atomic.AddInt32(&factoryCalls, 1)
			time.Sleep(10 * time.Millisecond)
			return mockApp, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	const goroutines = 50
	var barrier sync.WaitGroup
	barrier.Add(1)
	errs := make(chan error, goroutines)

	for i := 0; i < goroutines; i++ {
		go func() {
			barrier.Wait()
			_, err := d.getOrCreateApp("key1", "main:app", dir, "", nil, nil)
			errs <- err
		}()
	}

	barrier.Done()

	for i := 0; i < goroutines; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if calls := atomic.LoadInt32(&factoryCalls); calls != 1 {
		t.Errorf("expected factory to be called once, got %d", calls)
	}
}

func TestDynamicAppCleanup_EmptyApps(t *testing.T) {
	d, _ := NewDynamicApp("main:app", "", "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return &mockAppServer{}, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	err := d.Cleanup()
	if err != nil {
		t.Errorf("expected nil error for empty cleanup, got: %v", err)
	}
}

// ====================== waitForPortFile Tests ======================

func TestWaitForPortFile_Success(t *testing.T) {
	f, err := os.CreateTemp("", "portfile-*")
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err := f.WriteString("9090"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	port, err := waitForPortFile(path, 2*time.Second, nil, nil)
	if err != nil {
		t.Errorf("waitForPortFile: %v", err)
	}
	if port != 9090 {
		t.Errorf("expected port 9090, got %d", port)
	}
}

func TestWaitForPortFile_Timeout(t *testing.T) {
	f, err := os.CreateTemp("", "portfile-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	f.Close()
	// Empty file - will never have valid port

	_, err = waitForPortFile(f.Name(), 100*time.Millisecond, nil, nil)
	if err == nil {
		t.Error("expected timeout error")
	}
	if !strings.Contains(err.Error(), "not ready within") {
		t.Errorf("expected 'not ready within' in error, got: %v", err)
	}
}

func TestWaitForPortFile_InvalidContent(t *testing.T) {
	f, err := os.CreateTemp("", "portfile-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	f.WriteString("not-a-port")
	f.Close()

	_, err = waitForPortFile(f.Name(), 100*time.Millisecond, nil, nil)
	if err == nil {
		t.Error("expected error for invalid port content")
	}
}

func TestWaitForPortFile_EventuallyValidAfterTransientData(t *testing.T) {
	f, err := os.CreateTemp("", "portfile-*")
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	f.Close()
	defer os.Remove(path)

	go func() {
		_ = os.WriteFile(path, []byte(""), 0644)
		time.Sleep(30 * time.Millisecond)
		_ = os.WriteFile(path, []byte("partial"), 0644)
		time.Sleep(30 * time.Millisecond)
		_ = os.WriteFile(path, []byte("8123"), 0644)
	}()

	port, err := waitForPortFile(path, 2*time.Second, nil, nil)
	if err != nil {
		t.Fatalf("waitForPortFile: %v", err)
	}
	if port != 8123 {
		t.Fatalf("expected port 8123, got %d", port)
	}
}

func TestWaitForUnixSocket_Success(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	path := filepath.Join(os.TempDir(), fmt.Sprintf("csw-%d.sock", os.Getpid()))
	os.Remove(path)
	t.Cleanup(func() { os.Remove(path) })

	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	if err := waitForUnixSocket(path, 2*time.Second, nil, nil); err != nil {
		t.Fatalf("waitForUnixSocket: %v", err)
	}
}

func TestWaitForUnixSocket_Timeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	path := filepath.Join(t.TempDir(), "missing.sock")
	if err := waitForUnixSocket(path, 100*time.Millisecond, nil, nil); err == nil {
		t.Fatal("expected timeout error")
	} else if !strings.Contains(err.Error(), "not ready within") {
		t.Fatalf("expected 'not ready within' in error, got: %v", err)
	}
}

func TestWaitForUnixSocket_WorkerExited(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	path := filepath.Join(t.TempDir(), "missing.sock")
	exited := make(chan error, 1)
	exited <- errors.New("exit status 1")
	err := waitForUnixSocket(path, 2*time.Second, exited, nil)
	if err == nil {
		t.Fatal("expected worker-exited error")
	}
	if !errors.Is(err, errWorkerExited) {
		t.Fatalf("expected errWorkerExited, got: %v", err)
	}
}

func TestWaitForUnixSocket_SlowStartWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test")
	}
	prev := startTimeoutWarnAfter
	startTimeoutWarnAfter = 40 * time.Millisecond
	t.Cleanup(func() { startTimeoutWarnAfter = prev })

	path := filepath.Join(t.TempDir(), "missing.sock")
	core, logs := observedLogs()
	logger := zap.New(core)

	err := waitForUnixSocket(path, 200*time.Millisecond, nil, logger)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	found := false
	for _, e := range logs() {
		if strings.Contains(e, "taking a long time to load") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected slow-start warning log")
	}
}

// observedLogs returns a zap core that records warning messages.
func observedLogs() (zapcore.Core, func() []string) {
	var mu sync.Mutex
	var msgs []string
	core := &captureCore{msgs: &msgs, mu: &mu}
	return core, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(msgs))
		copy(out, msgs)
		return out
	}
}

type captureCore struct {
	msgs *[]string
	mu   *sync.Mutex
}

func (c *captureCore) Enabled(zapcore.Level) bool { return true }
func (c *captureCore) With([]zapcore.Field) zapcore.Core {
	return c
}
func (c *captureCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return ce.AddCore(ent, c)
}
func (c *captureCore) Write(ent zapcore.Entry, _ []zapcore.Field) error {
	c.mu.Lock()
	*c.msgs = append(*c.msgs, ent.Message)
	c.mu.Unlock()
	return nil
}
func (c *captureCore) Sync() error { return nil }

// ====================== dialWithRetry Tests ======================
// These tests exercise PythonWorker.dialWithRetry via HandleRequest using
// a minimally constructed worker (no Python process).

func newMinimalWorkerForDialTest(dialNet, dialAddr string) *PythonWorker {
	w := &PythonWorker{
		DialNet:  dialNet,
		DialAddr: dialAddr,
	}
	w.Transport = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return w.dialWithRetry(ctx)
		},
	}
	w.Proxy = &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.URL.Scheme = "http"
			req.Out.URL.Host = w.DialAddr
		},
		Transport: w.Transport,
	}
	return w
}

func TestDialWithRetry_ContextCanceled(t *testing.T) {
	w := newMinimalWorkerForDialTest("tcp", "127.0.0.1:37982") // nothing listening
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	r, _ := http.NewRequestWithContext(ctx, "GET", "http://example.com/", nil)
	w2 := &mockResponseWriter{headers: make(http.Header)}

	_ = w.HandleRequest(w2, r)
	// ReverseProxy writes 502 on dial error (incl. context canceled); HandleRequest returns nil
	if w2.statusCode != 502 {
		t.Errorf("expected 502 on context cancel, got status %d", w2.statusCode)
	}
}

func TestDialWithRetry_FailsAfterRetries(t *testing.T) {
	w := newMinimalWorkerForDialTest("tcp", "127.0.0.1:37983") // nothing listening

	r, _ := http.NewRequestWithContext(context.Background(), "GET", "http://example.com/", nil)
	w2 := &mockResponseWriter{headers: make(http.Header)}

	_ = w.HandleRequest(w2, r)
	// ReverseProxy writes 502 on connection failure; HandleRequest returns nil
	if w2.statusCode != 502 {
		t.Errorf("expected 502 after retries exhausted, got status %d, body: %s", w2.statusCode, w2.body)
	}
}

func TestDialWithRetry_EventualSuccess(t *testing.T) {
	// Start listener after a short delay to exercise retries
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := listener.Addr().String()
	listener.Close()

	// Rebind - listener is closed, so dial will fail initially
	started := make(chan struct{})
	var server *http.Server
	go func() {
		time.Sleep(150 * time.Millisecond) // allow a few failed dial attempts
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		server = &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(200)
				w.Write([]byte("ok"))
			}),
		}
		close(started)
		server.Serve(l)
	}()
	<-started

	w := newMinimalWorkerForDialTest("tcp", addr)
	r, _ := http.NewRequestWithContext(context.Background(), "GET", "http://example.com/", nil)
	w2 := &mockResponseWriter{headers: make(http.Header)}

	err = w.HandleRequest(w2, r)
	if err != nil {
		t.Errorf("expected success after retries, got: %v", err)
	}
	if server != nil {
		server.Close()
	}
}

// ====================== PythonWorkerGroup Tests ======================

func TestNewPythonWorkerGroup_InvalidPythonPath(t *testing.T) {
	tempDir := t.TempDir()
	os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(minimalWSGIApp), 0644)

	_, err := NewPythonWorkerGroup("wsgi", "app:app", tempDir, "", "", "sync", 1, "/nonexistent/python-not-found", "", "", nil, nil, 0, nil, nil)
	if err == nil {
		t.Fatal("expected error when python path is invalid")
	}
}

// app that ignores SIGTERM so Cleanup's 5s timeout path is exercised
const minimalWSGIAppIgnoringSIGTERM = `import signal
signal.signal(signal.SIGTERM, signal.SIG_IGN)
def app(environ, start_response):
    start_response('200 OK', [('Content-Type', 'text/plain')])
    return [b'ok']
`

func TestPythonWorkerCleanup_Timeout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 5s timeout test in short mode")
	}
	skipIfNoPython(t)

	tempDir := t.TempDir()
	os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(minimalWSGIAppIgnoringSIGTERM), 0644)

	wg, err := NewPythonWorkerGroup("wsgi", "app:app", tempDir, "", "", "sync", 1, "python3", "", "", nil, nil, 0, nil, nil)
	if err != nil {
		t.Fatalf("NewPythonWorkerGroup: %v", err)
	}
	// Cleanup sends SIGTERM; app ignores it; after 5s we Kill
	err = wg.Cleanup()
	if err != nil {
		t.Errorf("Cleanup: %v", err)
	}
}

func TestPythonWorkerGroup_Cleanup_NilReceiver(t *testing.T) {
	var wg *PythonWorkerGroup
	err := wg.Cleanup()
	if err != nil {
		t.Errorf("expected nil error for nil receiver, got: %v", err)
	}
}

func TestPythonWorkerGroup_Cleanup_EmptyWorkers(t *testing.T) {
	wg := &PythonWorkerGroup{
		Workers:    []*PythonWorker{},
		ScriptPath: "",
	}
	err := wg.Cleanup()
	if err != nil {
		t.Errorf("expected nil error, got: %v", err)
	}
}

// ====================== parsePythonDirective Tests ======================

func TestParsePythonDirective(t *testing.T) {
	d := caddyfile.NewTestDispenser("python main:app")
	h := httpcaddyfile.Helper{Dispenser: d}
	handler, err := parsePythonDirective(h)
	if err != nil {
		t.Fatalf("parsePythonDirective: %v", err)
	}
	if handler == nil {
		t.Fatal("expected non-nil handler")
	}
	cs, ok := handler.(CaddySnake)
	if !ok {
		t.Fatalf("expected CaddySnake, got %T", handler)
	}
	if cs.ModuleWsgi != "main:app" {
		t.Errorf("expected ModuleWsgi 'main:app', got %q", cs.ModuleWsgi)
	}
}

func TestParsePythonDirective_Block(t *testing.T) {
	d := caddyfile.NewTestDispenser(`python {
		module_wsgi main:app
		working_dir /tmp
		workers 2
	}`)
	h := httpcaddyfile.Helper{Dispenser: d}
	handler, err := parsePythonDirective(h)
	if err != nil {
		t.Fatalf("parsePythonDirective: %v", err)
	}
	cs, ok := handler.(CaddySnake)
	if !ok {
		t.Fatalf("expected CaddySnake, got %T", handler)
	}
	if cs.ModuleWsgi != "main:app" {
		t.Errorf("expected ModuleWsgi 'main:app', got %q", cs.ModuleWsgi)
	}
	if cs.WorkingDir != "/tmp" {
		t.Errorf("expected WorkingDir '/tmp', got %q", cs.WorkingDir)
	}
	if cs.Workers != "2" {
		t.Errorf("expected Workers '2', got %q", cs.Workers)
	}
}

func TestParsePythonDirective_ReturnsMiddlewareHandler(t *testing.T) {
	d := caddyfile.NewTestDispenser("python main:app")
	h := httpcaddyfile.Helper{Dispenser: d}
	handler, err := parsePythonDirective(h)
	if err != nil {
		t.Fatalf("parsePythonDirective: %v", err)
	}
	if _, ok := handler.(caddyhttp.MiddlewareHandler); !ok {
		t.Errorf("handler does not implement caddyhttp.MiddlewareHandler")
	}
}

func TestParsePythonDirective_InvalidCaddyfile(t *testing.T) {
	d := caddyfile.NewTestDispenser(`python {
		module_wsgi
	}`)
	h := httpcaddyfile.Helper{Dispenser: d}
	_, err := parsePythonDirective(h)
	if err == nil {
		t.Fatal("expected error for invalid caddyfile (missing module_wsgi arg)")
	}
}

func TestPythonDirectiveCaddyfileAdaptation(t *testing.T) {
	adapter := caddyfile.Adapter{
		ServerType: httpcaddyfile.ServerType{},
	}

	for _, tc := range []struct {
		name        string
		input       string
		expectError bool
		contains    []string
	}{
		{
			name: "path prefixed site level",
			input: `:9080 {
				python /api/* {
					module_asgi "main:app"
				}
			}`,
			contains: []string{`"handler":"python"`, `"/api/*"`, `"module_asgi":"main:app"`},
		},
		{
			name: "site level block without matcher",
			input: `:9080 {
				python {
					module_wsgi "main:app"
				}
			}`,
			contains: []string{`"handler":"python"`, `"module_wsgi":"main:app"`},
		},
		{
			name: "shorthand wsgi module",
			input: `:9080 {
				python main:app
			}`,
			contains: []string{`"handler":"python"`, `"module_wsgi":"main:app"`},
		},
		{
			name: "route block backwards compat",
			input: `:9080 {
				route /api {
					python {
						module_asgi "main:app"
					}
				}
			}`,
			contains: []string{`"handler":"python"`, `"/api"`, `"module_asgi":"main:app"`},
		},
		{
			name: "path prefixed with fallback respond",
			input: `:9080 {
				python /item/* {
					module_wsgi "main:app"
				}
				respond 404
			}`,
			contains: []string{`"handler":"python"`, `"/item/*"`, `"handler":"static_response"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := adapter.Adapt([]byte(tc.input), nil)
			if tc.expectError {
				if err == nil {
					t.Fatal("expected adaptation error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected adaptation error: %v", err)
			}
			outStr := string(out)
			for _, want := range tc.contains {
				if !strings.Contains(outStr, want) {
					t.Errorf("adapted JSON missing %q\n%s", want, outStr)
				}
			}
			if !json.Valid(out) {
				t.Fatalf("adapted output is not valid JSON: %s", outStr)
			}
		})
	}
}

func TestPythonDirectiveCaddyfileRouteOrder(t *testing.T) {
	// Regression for #179: path-prefixed python blocks must be evaluated before
	// a catch-all route block (e.g. SPA file_server), not after it.
	input := `:9000 {
		encode
		python /docs {
			module_asgi "__init__:app"
		}
		python /openapi.json {
			module_asgi "__init__:app"
		}
		python /api/v1/* {
			module_asgi "__init__:app"
		}
		route {
			root * /web/dist
			try_files {path} /index.html
			file_server
		}
	}`
	adapter := caddyfile.Adapter{ServerType: httpcaddyfile.ServerType{}}
	out, _, err := adapter.Adapt([]byte(input), nil)
	if err != nil {
		t.Fatalf("unexpected adaptation error: %v", err)
	}

	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []json.RawMessage `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatalf("unmarshal adapted config: %v", err)
	}

	var routes []json.RawMessage
	for _, srv := range cfg.Apps.HTTP.Servers {
		routes = srv.Routes
		break
	}
	if len(routes) == 0 {
		t.Fatal("expected at least one route")
	}

	var pythonIdxs []int
	lastFileServer := -1
	for i, routeRaw := range routes {
		routeStr := string(routeRaw)
		if strings.Contains(routeStr, `"handler":"python"`) {
			pythonIdxs = append(pythonIdxs, i)
		}
		if strings.Contains(routeStr, `"handler":"file_server"`) {
			lastFileServer = i
		}
	}

	// All three path-prefixed python blocks must be present.
	if len(pythonIdxs) != 3 {
		t.Fatalf("expected 3 python routes, found %d:\n%s", len(pythonIdxs), string(out))
	}
	if lastFileServer < 0 {
		t.Fatalf("no file_server route found in adapted config:\n%s", string(out))
	}

	// Every python route must come before the catch-all file_server route.
	for _, idx := range pythonIdxs {
		if idx > lastFileServer {
			t.Fatalf("python route at index %d should come before file_server at index %d\n%s",
				idx, lastFileServer, string(out))
		}
	}

	// Sanity check: each expected path is routed to python.
	for _, path := range []string{"/docs", "/openapi.json", "/api/v1/*"} {
		found := false
		for _, idx := range pythonIdxs {
			if strings.Contains(string(routes[idx]), path) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected a python route matching %q\n%s", path, string(out))
		}
	}
}

func TestDynamicAppResolveWithNilReplacer(t *testing.T) {
	d, _ := NewDynamicApp("main:app", "/home/static", "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return nil, nil
		},
		zap.NewNop(),
		false,
		nil, defaultDynamicAppLimits(),
	)

	ctx := context.WithValue(context.Background(), caddy.ReplacerCtxKey, (*caddy.Replacer)(nil))
	r := &http.Request{}
	r = r.WithContext(ctx)

	_, module, dir, _, _, _ := d.resolve(r)
	if module != "main:app" {
		t.Errorf("expected 'main:app', got %q", module)
	}
	if dir != "/home/static" {
		t.Errorf("expected '/home/static', got %q", dir)
	}
}

// ====================== Integration Tests: Real Python Workers ======================

func skipIfNoPython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skipf("python3 not found in PATH, skipping integration test: %v", err)
	}
}

const minimalWSGIApp = `def app(environ, start_response):
    start_response('200 OK', [('Content-Type', 'text/plain')])
    return [b'Hello from Python']
`

const minimalASGIApp = `async def app(scope, receive, send):
    await send({"type": "http.response.start", "status": 200, "headers": [[b"content-type", b"text/plain"]]})
    await send({"type": "http.response.body", "body": b"Hello from ASGI"})
`

func TestPythonWorkerGroup_LoadsAndServesWSGI(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	tempDir := t.TempDir()
	appPath := filepath.Join(tempDir, "app.py")
	if err := os.WriteFile(appPath, []byte(minimalWSGIApp), 0644); err != nil {
		t.Fatalf("failed to write app.py: %v", err)
	}

	wg, err := NewPythonWorkerGroup("wsgi", "app:app", tempDir, "", "", "sync", 1, "python3", "", "", nil, nil, 0, nil, nil)
	if err != nil {
		t.Fatalf("NewPythonWorkerGroup failed: %v", err)
	}
	defer wg.Cleanup()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer listener.Close()

	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = wg.HandleRequest(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go server.Serve(listener)
	defer server.Close()

	baseURL := "http://" + listener.Addr().String()
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET request failed: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("expected status 200, got %d; body: %s", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte("Hello from Python")) {
		t.Errorf("expected body to contain 'Hello from Python', got: %s", body)
	}
}

func TestPythonWorkerGroup_LoadsAndServesASGI(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	tempDir := t.TempDir()
	appPath := filepath.Join(tempDir, "app.py")
	if err := os.WriteFile(appPath, []byte(minimalASGIApp), 0644); err != nil {
		t.Fatalf("failed to write app.py: %v", err)
	}

	wg, err := NewPythonWorkerGroup("asgi", "app:app", tempDir, "", "", "uvloop", 1, "python3", "", "", nil, nil, 0, nil, nil)
	if err != nil {
		t.Fatalf("NewPythonWorkerGroup failed: %v", err)
	}
	defer wg.Cleanup()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer listener.Close()

	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = wg.HandleRequest(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go server.Serve(listener)
	defer server.Close()

	baseURL := "http://" + listener.Addr().String()
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET request failed: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("expected status 200, got %d; body: %s", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte("Hello from ASGI")) {
		t.Errorf("expected body to contain 'Hello from ASGI', got: %s", body)
	}
}

// countingASGIApp streams the request body and returns the byte count. It does
// not buffer the upload, so multi-hundred-megabyte (and larger) POSTs stay
// within worker memory limits.
const countingASGIApp = `async def app(scope, receive, send):
    if scope["type"] != "http":
        return
    n = 0
    more = True
    while more:
        event = await receive()
        if event["type"] != "http.request":
            break
        n += len(event.get("body") or b"")
        more = bool(event.get("more_body", False))
    body = str(n).encode("ascii")
    await send({"type": "http.response.start", "status": 200, "headers": [(b"content-type", b"text/plain")]})
    await send({"type": "http.response.body", "body": body})
`

// countingWSGIApp streams wsgi.input and returns the byte count.
const countingWSGIApp = `def app(environ, start_response):
    n = 0
    inp = environ["wsgi.input"]
    while True:
        chunk = inp.read(65536)
        if not chunk:
            break
        n += len(chunk)
    start_response("200 OK", [("Content-Type", "text/plain")])
    return [str(n).encode("ascii")]
`

// infiniteZeros is an infinite stream of zero bytes for large-upload tests.
type infiniteZeros struct{}

func (infiniteZeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func serveWorkerGroup(t *testing.T, wg *PythonWorkerGroup) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = wg.HandleRequest(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	return "http://" + listener.Addr().String()
}

func serveCaddySnake(t *testing.T, f *CaddySnake) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			err := f.ServeHTTP(w, r, nil)
			if err == nil {
				return
			}
			var he caddyhttp.HandlerError
			if errors.As(err, &he) && he.StatusCode > 0 {
				http.Error(w, he.Error(), he.StatusCode)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	return "http://" + listener.Addr().String()
}

func TestCaddySnake_RequestBodyMaxSize(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	const maxBytes int64 = 1024
	cases := []struct {
		name    string
		iface   string
		runtime string
		appSrc  string
	}{
		{name: "asgi", iface: "asgi", runtime: "uvloop", appSrc: countingASGIApp},
		{name: "wsgi", iface: "wsgi", runtime: "sync", appSrc: countingWSGIApp},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(tc.appSrc), 0644); err != nil {
				t.Fatalf("failed to write app.py: %v", err)
			}
			wg, err := NewPythonWorkerGroup(tc.iface, "app:app", tempDir, "", "", tc.runtime, 1, "python3", "", "", nil, nil, 0, nil, nil)
			if err != nil {
				t.Fatalf("NewPythonWorkerGroup failed: %v", err)
			}
			t.Cleanup(func() { _ = wg.Cleanup() })

			f := &CaddySnake{app: wg, requestBodyMaxBytes: maxBytes}
			baseURL := serveCaddySnake(t, f)

			resp := postZeroUpload(t, baseURL, 512)
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("read under-limit response: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("under-limit status %d, body %q", resp.StatusCode, body)
			}
			if got := string(body); got != "512" {
				t.Fatalf("under-limit counted %s bytes, want 512", got)
			}

			resp = postZeroUpload(t, baseURL, 2048)
			body, err = io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("read over-limit response: %v", err)
			}
			if resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Fatalf("over-limit status %d, body %q; want 413", resp.StatusCode, body)
			}

			resp = postZeroUpload(t, baseURL, 64)
			body, err = io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("read follow-up response: %v", err)
			}
			if resp.StatusCode != http.StatusOK || string(body) != "64" {
				t.Fatalf("follow-up after 413: status %d body %q", resp.StatusCode, body)
			}
		})
	}
}

func postZeroUpload(t *testing.T, baseURL string, size int64) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/upload", io.LimitReader(infiniteZeros{}, size))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Del("Expect")
	client := &http.Client{Timeout: 3 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %d-byte upload failed: %v", size, err)
	}
	return resp
}

func TestPythonWorkerGroup_ASGILargeUpload(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	// Just over the historical 128 MiB worker body cap that closed the Unix
	// socket mid-upload (https://github.com/mliezun/caddy-snake/issues/239).
	const size int64 = 140 * 1024 * 1024

	tempDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(countingASGIApp), 0644); err != nil {
		t.Fatalf("failed to write app.py: %v", err)
	}

	var logBuf bytes.Buffer
	logger := zap.New(zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		zapcore.AddSync(&logBuf),
		zapcore.ErrorLevel,
	))

	wg, err := NewPythonWorkerGroup("asgi", "app:app", tempDir, "", "", "uvloop", 1, "python3", "", "", nil, nil, 0, nil, logger)
	if err != nil {
		t.Fatalf("NewPythonWorkerGroup failed: %v", err)
	}
	defer wg.Cleanup()

	baseURL := serveWorkerGroup(t, wg)

	resp := postZeroUpload(t, baseURL, size)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("140MiB upload: status %d, body %q, worker logs: %s", resp.StatusCode, body, logBuf.String())
	}
	if got := string(body); got != strconv.FormatInt(size, 10) {
		t.Fatalf("140MiB upload: counted %s bytes, want %d; worker logs: %s", got, size, logBuf.String())
	}

	// The worker process must still be alive after the large upload.
	resp, err = http.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("follow-up GET after large upload failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("follow-up GET status %d, worker logs: %s", resp.StatusCode, logBuf.String())
	}
}

func TestPythonWorkerGroup_ASGIMultiGigabyteUpload(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if os.Getenv("CADDYSNAKE_MULTI_GB_UPLOAD") == "" {
		t.Skip("set CADDYSNAKE_MULTI_GB_UPLOAD=1 to run a 2GiB streaming upload")
	}
	skipIfNoPython(t)

	const size int64 = 2 * 1024 * 1024 * 1024

	tempDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(countingASGIApp), 0644); err != nil {
		t.Fatalf("failed to write app.py: %v", err)
	}

	wg, err := NewPythonWorkerGroup("asgi", "app:app", tempDir, "", "", "uvloop", 1, "python3", "", "", nil, nil, 0, nil, nil)
	if err != nil {
		t.Fatalf("NewPythonWorkerGroup failed: %v", err)
	}
	defer wg.Cleanup()

	baseURL := serveWorkerGroup(t, wg)
	resp := postZeroUpload(t, baseURL, size)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("2GiB upload: status %d, body %q", resp.StatusCode, body)
	}
	if got := string(body); got != strconv.FormatInt(size, 10) {
		t.Fatalf("2GiB upload: counted %s bytes, want %d", got, size)
	}
}

const pathEncodingWSGIApp = `def app(environ, start_response):
    path = environ.get("PATH_INFO", "")
    body = (",".join(hex(ord(c)) for c in path)).encode("ascii")
    start_response("200 OK", [("Content-Type", "text/plain")])
    return [body]
`

const pathEncodingASGIApp = `async def app(scope, receive, send):
    if scope["type"] != "http":
        return
    path = scope["path"]
    raw = scope.get("raw_path", b"")
    body = ("path=" + ",".join(hex(ord(c)) for c in path) + "\nraw=" + raw.hex()).encode("ascii")
    await send({"type": "http.response.start", "status": 200, "headers": [[b"content-type", b"text/plain"]]})
    await send({"type": "http.response.body", "body": body})
`

func startWorkerHTTPServer(t *testing.T, iface, app, dir, runtime string) (baseURL string, cleanup func()) {
	t.Helper()
	wg, err := NewPythonWorkerGroup(iface, app, dir, "", "", runtime, 1, "python3", "", "", nil, nil, 0, nil, nil)
	if err != nil {
		t.Fatalf("NewPythonWorkerGroup failed: %v", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		wg.Cleanup()
		t.Fatalf("failed to listen: %v", err)
	}

	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = wg.HandleRequest(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go server.Serve(listener)

	return "http://" + listener.Addr().String(), func() {
		server.Close()
		listener.Close()
		wg.Cleanup()
	}
}

func getBody(t *testing.T, rawURL string) string {
	t.Helper()
	resp, err := http.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: status %d body %s", rawURL, resp.StatusCode, body)
	}
	return string(body)
}

func rawGetTarget(t *testing.T, baseURL, target string) string {
	t.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n", target)
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response for %s: %v", target, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: status %d body %s", target, resp.StatusCode, body)
	}
	return string(body)
}

func asgiPathOrds(body string) string {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "path=") {
			return strings.TrimPrefix(line, "path=")
		}
	}
	return body
}

func TestPythonWorkerGroup_WSGIPathEncoding(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	tempDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(pathEncodingWSGIApp), 0644); err != nil {
		t.Fatal(err)
	}
	baseURL, cleanup := startWorkerHTTPServer(t, "wsgi", "app:app", tempDir, "sync")
	defer cleanup()

	// PEP 3333: PATH_INFO is latin-1 of the UTF-8 octets for åäö (issue #237).
	want := "0x2f,0xc3,0xa5,0xc3,0xa4,0xc3,0xb6"
	if got := getBody(t, baseURL+"/åäö"); got != want {
		t.Errorf("unicode URL PATH_INFO ords = %q, want %q", got, want)
	}
	if got := getBody(t, baseURL+"/%C3%A5%C3%A4%C3%B6"); got != want {
		t.Errorf("percent-encoded URL PATH_INFO ords = %q, want %q", got, want)
	}
	wantCJK := "0x2f,0xe6,0x97,0xa5"
	if got := getBody(t, baseURL+"/日"); got != wantCJK {
		t.Errorf("CJK PATH_INFO ords = %q, want %q", got, wantCJK)
	}
	wantEmoji := "0x2f,0xf0,0x9f,0x90,0x8d"
	if got := getBody(t, baseURL+"/🐍"); got != wantEmoji {
		t.Errorf("emoji PATH_INFO ords = %q, want %q", got, wantEmoji)
	}
	if got := getBody(t, baseURL+"/a%2Fb"); got != "0x2f,0x61,0x2f,0x62" {
		t.Errorf("%%2F PATH_INFO ords = %q, want decoded slash", got)
	}
}

func TestPythonWorkerGroup_ASGIPathEncoding(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	tempDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tempDir, "app.py"), []byte(pathEncodingASGIApp), 0644); err != nil {
		t.Fatal(err)
	}
	baseURL, cleanup := startWorkerHTTPServer(t, "asgi", "app:app", tempDir, "uvloop")
	defer cleanup()

	body := getBody(t, baseURL+"/åäö")
	if !strings.Contains(body, "path=0x2f,0xe5,0xe4,0xf6") {
		t.Errorf("ASGI path ords = %q, want unicode åäö", body)
	}
	if !strings.Contains(body, "raw=") {
		t.Errorf("ASGI missing raw_path: %q", body)
	}
	body = getBody(t, baseURL+"/日")
	if !strings.Contains(body, "path=0x2f,0x65e5") {
		t.Errorf("ASGI CJK path ords = %q, want U+65E5", body)
	}
}

func TestPythonWorkerGroup_PathEncodingMatrix(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	skipIfNoPython(t)

	cases := []struct {
		name   string
		target string
		wsgi   string
		asgi   string
	}{
		{"issue237_utf8", "/%C3%A5%C3%A4%C3%B6", "0x2f,0xc3,0xa5,0xc3,0xa4,0xc3,0xb6", "0x2f,0xe5,0xe4,0xf6"},
		{"utf8_lowercase_hex", "/%c3%a5", "0x2f,0xc3,0xa5", "0x2f,0xe5"},
		{"iso8859_1_e5", "/%E5", "0x2f,0xe5", "0x2f,0xfffd"},
		{"iso8859_1_ff", "/%FF", "0x2f,0xff", "0x2f,0xfffd"},
		{"euro", "/%E2%82%AC", "0x2f,0xe2,0x82,0xac", "0x2f,0x20ac"},
		{"cjk", "/%E6%97%A5", "0x2f,0xe6,0x97,0xa5", "0x2f,0x65e5"},
		{"emoji", "/%F0%9F%90%8D", "0x2f,0xf0,0x9f,0x90,0x8d", "0x2f,0x1f40d"},
		{"nfc_cafe", "/caf%C3%A9", "0x2f,0x63,0x61,0x66,0xc3,0xa9", "0x2f,0x63,0x61,0x66,0xe9"},
		{"nfd_cafe", "/cafe%CC%81", "0x2f,0x63,0x61,0x66,0x65,0xcc,0x81", "0x2f,0x63,0x61,0x66,0x65,0x301"},
		{"space", "/hello%20world", "0x2f,0x68,0x65,0x6c,0x6c,0x6f,0x20,0x77,0x6f,0x72,0x6c,0x64", "0x2f,0x68,0x65,0x6c,0x6c,0x6f,0x20,0x77,0x6f,0x72,0x6c,0x64"},
		{"plus", "/a+b", "0x2f,0x61,0x2b,0x62", "0x2f,0x61,0x2b,0x62"},
		{"percent_2b", "/%2B", "0x2f,0x2b", "0x2f,0x2b"},
		{"tilde", "/%7E", "0x2f,0x7e", "0x2f,0x7e"},
		{"encoded_slash", "/a%2Fb", "0x2f,0x61,0x2f,0x62", "0x2f,0x61,0x2f,0x62"},
		{"double_encoded_slash", "/a%252Fb", "0x2f,0x61,0x25,0x32,0x46,0x62", "0x2f,0x61,0x25,0x32,0x46,0x62"},
		{"encoded_question", "/%3Ffoo", "0x2f,0x3f,0x66,0x6f,0x6f", "0x2f,0x3f,0x66,0x6f,0x6f"},
		{"raw_utf8_aao", "/" + "åäö", "0x2f,0xc3,0xa5,0xc3,0xa4,0xc3,0xb6", "0x2f,0xe5,0xe4,0xf6"},
	}

	wsgiDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsgiDir, "app.py"), []byte(pathEncodingWSGIApp), 0644); err != nil {
		t.Fatal(err)
	}
	wsgiURL, wsgiCleanup := startWorkerHTTPServer(t, "wsgi", "app:app", wsgiDir, "sync")
	defer wsgiCleanup()

	asgiDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(asgiDir, "app.py"), []byte(pathEncodingASGIApp), 0644); err != nil {
		t.Fatal(err)
	}
	asgiURL, asgiCleanup := startWorkerHTTPServer(t, "asgi", "app:app", asgiDir, "uvloop")
	defer asgiCleanup()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rawGetTarget(t, wsgiURL, tc.target); got != tc.wsgi {
				t.Errorf("WSGI PATH_INFO ords = %q, want %q", got, tc.wsgi)
			}
			if got := asgiPathOrds(rawGetTarget(t, asgiURL, tc.target)); got != tc.asgi {
				t.Errorf("ASGI path ords = %q, want %q", got, tc.asgi)
			}
		})
	}

	// IIS-style %uXXXX is not RFC 3986. Python leaves it literal when the
	// request reaches the worker. Go's net/http may reject the request-target
	// as a malformed percent-escape (400) before that, depending on version.
	t.Run("iis_percent_u", func(t *testing.T) {
		host := strings.TrimPrefix(wsgiURL, "http://")
		conn, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("GET /%u00E5 HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		switch resp.StatusCode {
		case http.StatusBadRequest:
			// net/http treated "%u0" as an invalid percent-escape.
		case http.StatusOK:
			const want = "0x2f,0x25,0x75,0x30,0x30,0x45,0x35" // /%u00E5 as latin-1
			if got := string(body); got != want {
				t.Fatalf("IIS %%uXXXX PATH_INFO ords = %q, want %q", got, want)
			}
		default:
			t.Fatalf("IIS %%uXXXX: status %d, want 400 or 200 with literal PATH_INFO; body %s", resp.StatusCode, body)
		}
	})
}

// withTrustedProxyVar marks req the way Caddy's server does for peers listed in
// servers { trusted_proxies ... }.
func withTrustedProxyVar(req *http.Request, trusted bool) *http.Request {
	vars := map[string]any{caddyhttp.TrustedProxyVarKey: trusted}
	return req.WithContext(context.WithValue(req.Context(), caddyhttp.VarsCtxKey, vars))
}

func TestSetPythonWorkerOutboundHeaders_XForwardedChainAndTrusted(t *testing.T) {
	inReq := httptest.NewRequest(http.MethodGet, "http://example.com/foo", nil)
	inReq.RemoteAddr = "203.0.113.5:12345"
	inReq.Header.Set("X-Forwarded-For", "198.51.100.1")
	inReq = withTrustedProxyVar(inReq, true)

	outReq := inReq.Clone(context.Background())
	pr := &httputil.ProxyRequest{In: inReq, Out: outReq}
	setPythonWorkerOutboundHeaders(pr, "127.0.0.1:9999", "worker-secret")

	if got := pr.Out.Header.Get("X-Forwarded-For"); got != "198.51.100.1, 203.0.113.5" {
		t.Fatalf("X-Forwarded-For = %q, want %q", got, "198.51.100.1, 203.0.113.5")
	}
	if got := pr.Out.Header.Get(caddySnakeRemoteAddrHeader); got != "203.0.113.5" {
		t.Fatalf("Caddy-Snake-Remote-Addr = %q", got)
	}
	if got := pr.Out.Header.Get(caddySnakeRemotePortHeader); got != "12345" {
		t.Fatalf("Caddy-Snake-Remote-Port = %q", got)
	}
	if pr.Out.URL.String() != "http://127.0.0.1:9999/foo" {
		t.Fatalf("out URL = %s", pr.Out.URL.String())
	}
}

func TestSetPythonWorkerOutboundHeaders_TrustedProxyKeepsProtoAndHost(t *testing.T) {
	// TLS-terminating proxy forwards plain HTTP (In.TLS == nil) with its view.
	inReq := httptest.NewRequest(http.MethodGet, "http://caddy:80/login", nil)
	inReq.RemoteAddr = "172.18.0.3:40000"
	inReq.Header.Set("X-Forwarded-Proto", "https")
	inReq.Header.Set("X-Forwarded-Host", "app.example.com")
	inReq.Header.Set("X-Forwarded-For", "198.51.100.1")
	inReq = withTrustedProxyVar(inReq, true)

	outReq := inReq.Clone(inReq.Context())
	// ReverseProxy (Rewrite mode) strips these from Out before Rewrite runs.
	outReq.Header.Del("X-Forwarded-Proto")
	outReq.Header.Del("X-Forwarded-Host")
	outReq.Header.Del("X-Forwarded-For")
	setPythonWorkerOutboundHeaders(&httputil.ProxyRequest{In: inReq, Out: outReq}, "127.0.0.1:1", "")

	for h, want := range map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Host":  "app.example.com",
		"X-Forwarded-For":   "198.51.100.1, 172.18.0.3",
	} {
		if got := outReq.Header.Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}
}

func TestSetPythonWorkerOutboundHeaders_TrustedProxyUsesLastProtoAndHost(t *testing.T) {
	inReq := httptest.NewRequest(http.MethodGet, "http://caddy:80/login", nil)
	inReq.RemoteAddr = "172.18.0.3:40000"
	inReq.Header.Add("X-Forwarded-Proto", "http")
	inReq.Header.Add("X-Forwarded-Proto", "https")
	inReq.Header.Add("X-Forwarded-Host", "first.example.com")
	inReq.Header.Add("X-Forwarded-Host", "app.example.com")
	inReq = withTrustedProxyVar(inReq, true)

	outReq := inReq.Clone(inReq.Context())
	setPythonWorkerOutboundHeaders(&httputil.ProxyRequest{In: inReq, Out: outReq}, "127.0.0.1:1", "")

	for header, want := range map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Host":  "app.example.com",
	} {
		if got := outReq.Header.Values(header); !slices.Equal(got, []string{want}) {
			t.Errorf("%s = %q, want [%q]", header, got, want)
		}
	}
}

func TestSetPythonWorkerOutboundHeaders_TrustedProxyWithoutHeadersUsesHop(t *testing.T) {
	inReq := httptest.NewRequest(http.MethodGet, "http://caddy:80/", nil)
	inReq.RemoteAddr = "10.0.0.2:5000"
	inReq = withTrustedProxyVar(inReq, true)

	outReq := inReq.Clone(inReq.Context())
	setPythonWorkerOutboundHeaders(&httputil.ProxyRequest{In: inReq, Out: outReq}, "127.0.0.1:1", "")

	for h, want := range map[string]string{
		"X-Forwarded-Proto": "http",
		"X-Forwarded-Host":  "caddy:80",
		"X-Forwarded-For":   "10.0.0.2",
	} {
		if got := outReq.Header.Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}
}

func TestSetPythonWorkerOutboundHeaders_UntrustedClientCannotSpoofForwarded(t *testing.T) {
	for name, inReq := range map[string]*http.Request{
		"no vars in context":  httptest.NewRequest(http.MethodGet, "http://example.com/", nil),
		"trusted_proxy=false": withTrustedProxyVar(httptest.NewRequest(http.MethodGet, "http://example.com/", nil), false),
	} {
		t.Run(name, func(t *testing.T) {
			inReq.RemoteAddr = "203.0.113.9:1234"
			inReq.Header.Set("X-Forwarded-Proto", "https")
			inReq.Header.Set("X-Forwarded-Host", "evil.example")
			inReq.Header.Set("X-Forwarded-For", "6.6.6.6")

			outReq := inReq.Clone(inReq.Context())
			setPythonWorkerOutboundHeaders(&httputil.ProxyRequest{In: inReq, Out: outReq}, "127.0.0.1:1", "")

			for h, want := range map[string]string{
				"X-Forwarded-Proto": "http",
				"X-Forwarded-Host":  "example.com",
				"X-Forwarded-For":   "203.0.113.9",
			} {
				if got := outReq.Header.Get(h); got != want {
					t.Errorf("%s = %q, want %q", h, got, want)
				}
			}
		})
	}
}

func TestSetPythonWorkerOutboundHeaders_TrustedUnixSocketPeerKeepsChain(t *testing.T) {
	inReq := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	inReq.RemoteAddr = "@"
	inReq.Header.Set("X-Forwarded-For", "198.51.100.1")
	inReq.Header.Set("X-Forwarded-Proto", "https")
	inReq = withTrustedProxyVar(inReq, true)

	outReq := inReq.Clone(inReq.Context())
	setPythonWorkerOutboundHeaders(&httputil.ProxyRequest{In: inReq, Out: outReq}, "127.0.0.1:1", "")

	if got := outReq.Header.Get("X-Forwarded-For"); got != "198.51.100.1" {
		t.Errorf("X-Forwarded-For = %q, want %q", got, "198.51.100.1")
	}
	if got := outReq.Header.Get("X-Forwarded-Proto"); got != "https" {
		t.Errorf("X-Forwarded-Proto = %q, want https", got)
	}
}

func TestSetPythonWorkerOutboundHeaders_NoPriorXFFIPv6(t *testing.T) {
	inReq := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	inReq.RemoteAddr = "[2001:db8::1]:49322"
	inReq.TLS = &tls.ConnectionState{} // emulate TLS for SetXForwarded proto

	outReq := inReq.Clone(context.Background())
	setPythonWorkerOutboundHeaders(&httputil.ProxyRequest{In: inReq, Out: outReq}, "/tmp/sock", "tok")

	if got := outReq.Header.Get("X-Forwarded-For"); got != "2001:db8::1" {
		t.Fatalf("X-Forwarded-For = %q", got)
	}
	if got := outReq.Header.Get(caddySnakeRemoteAddrHeader); got != "2001:db8::1" {
		t.Fatalf("Caddy-Snake-Remote-Addr = %q", got)
	}
	if got := outReq.Header.Get(caddySnakeRemotePortHeader); got != "49322" {
		t.Fatalf("Caddy-Snake-Remote-Port = %q", got)
	}
	if outReq.Header.Get("X-Forwarded-Proto") != "https" {
		t.Fatalf("X-Forwarded-Proto = %q", outReq.Header.Get("X-Forwarded-Proto"))
	}
}

func TestSetPythonWorkerOutboundHeaders_StripsSpoofedTrustedHeaders(t *testing.T) {
	inReq := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	inReq.RemoteAddr = "192.0.2.1:80"
	inReq.Header.Set(caddySnakeRemoteAddrHeader, "6.6.6.6")
	inReq.Header.Set(caddySnakeRemotePortHeader, "99999")

	outReq := inReq.Clone(context.Background())
	setPythonWorkerOutboundHeaders(&httputil.ProxyRequest{In: inReq, Out: outReq}, "127.0.0.1:1", "")

	if got := outReq.Header.Get(caddySnakeRemoteAddrHeader); got != "192.0.2.1" {
		t.Fatalf("trusted addr after spoof strip = %q", got)
	}
	if got := outReq.Header.Get(caddySnakeRemotePortHeader); got != "80" {
		t.Fatalf("trusted port after spoof strip = %q", got)
	}
}

func TestDynamicAppMaxApps(t *testing.T) {
	limits := DynamicAppLimits{MaxApps: 1, MaxConcurrency: 4, FailureTTL: time.Second}
	d, err := NewDynamicApp("main:app", "/tmp", "", nil, nil,
		func(module, dir, venv string, envFiles []string, envVars map[string]string) (AppServer, error) {
			return &mockAppServer{}, nil
		},
		zap.NewNop(),
		false,
		nil,
		limits,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Cleanup()

	dir1 := mkdirDynamicTestDir(t, "one")
	dir2 := mkdirDynamicTestDir(t, "two")

	_, err = d.getOrCreateApp("key1", "main:app", dir1, "", nil, nil)
	if err != nil {
		t.Fatalf("first app: %v", err)
	}
	d.mu.Lock()
	d.inUse["key1"] = 1
	d.mu.Unlock()
	_, err = d.getOrCreateApp("key2", "main:app", dir2, "", nil, nil)
	if !errors.Is(err, ErrDynamicAppCapacity) {
		t.Fatalf("expected ErrDynamicAppCapacity, got %v", err)
	}
}

func TestDynamicAppCacheKeyCollisionSafe(t *testing.T) {
	dir := t.TempDir()
	a := map[string]string{"B": "2", "A": "1"}
	b := map[string]string{"A": "1", "B": "2"}
	k1 := dynamicAppCacheKey("main:app", dir, "", nil, a)
	k2 := dynamicAppCacheKey("main:app", dir, "", nil, b)
	if k1 != k2 {
		t.Fatalf("env key order changed cache key: %q vs %q", k1, k2)
	}
	k3 := dynamicAppCacheKey("main:app", dir, "", nil, map[string]string{"A": "1", "B": "3"})
	if k1 == k3 {
		t.Fatal("different env values must produce different keys")
	}
}

func TestSystemPython(t *testing.T) {
	found := func(string) (string, error) { return "python", nil }
	missing := func(string) (string, error) { return "", errors.New("not found") }
	if got := systemPython("windows", found); got != "python" {
		t.Errorf("windows with python installed = %q", got)
	}
	if got := systemPython("windows", missing); got != "python3" {
		t.Errorf("windows without python = %q", got)
	}
	if got := systemPython("linux", found); got != "python3" {
		t.Errorf("linux = %q", got)
	}
}
