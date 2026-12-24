package internal

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	old := fallbackConfig
	t.Cleanup(func() { fallbackConfig = old })
	fallbackConfig = filepath.Join(dir, "etc.yml")
	c, err := LoadConfig(dir)
	if err != nil || c.Debounce != defaultDebounce || c.Git.URL != "" || c.Git.Pull != defaultPull {
		t.Fatalf("missing config should give defaults: %+v %v", c, err)
	}
	if c.Credentials.File != DefaultCreds {
		t.Fatalf("credentials defaults: %+v", c.Credentials)
	}
	if err := os.WriteFile(fallbackConfig, []byte("git:\n  url: https://example/etc.git\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if c, err = LoadConfig(dir); err != nil || c.Git.URL != "https://example/etc.git" {
		t.Fatalf("fallback config not read: %+v %v", c, err)
	}
	file := filepath.Join(dir, configName)
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("git:\n  url: ssh://git@example/stacks.git\n  branch: main\n  pull: 5m\n")
	c, err = LoadConfig(dir)
	if err != nil || c.Debounce != defaultDebounce || c.Git.URL != "ssh://git@example/stacks.git" || c.Git.Branch != "main" || c.Git.Pull != Duration(5*time.Minute) {
		t.Fatalf("bad config %+v: %v", c, err)
	}
	write("credentials:\n  file: drover/creds.sops.yaml\n")
	if c, err = LoadConfig(dir); err != nil || c.Credentials.File != "drover/creds.sops.yaml" {
		t.Fatalf("credentials config %+v: %v", c.Credentials, err)
	}
	write("notify:\n  url: https://bot/webhook/sendmessage\n  channel: \"#ops\"\n")
	if c, err = LoadConfig(dir); err != nil || c.Notify.URL != "https://bot/webhook/sendmessage" || c.Notify.Channel != "#ops" {
		t.Fatalf("notify config %+v: %v", c.Notify, err)
	}
	for in, want := range map[string]Duration{
		"git:\n  url: x\n":    defaultPull,
		"git:\n  pull: 0\n":   0,
		"git:\n  pull: 0s\n":  0,
		"git:\n  pull: 30s\n": Duration(30 * time.Second),
		"debounce: 1s\n":      defaultPull,
	} {
		write(in)
		if c, err := LoadConfig(dir); err != nil || c.Git.Pull != want {
			t.Errorf("%q: pull %v, want %v (%v)", in, c.Git.Pull, want, err)
		}
	}
	for _, bad := range []string{
		"git:\n  pull: 300\n",
		"git:\n  pull: -1s\n",
		"git:\n  pull: [5m]\n",
		"git:\n  branch: main\n",
		"git:\n  push: true\n",
		"stacks: []\n",
		"debounce: -1s\n",
		"credentials:\n  file: ../creds.yaml\n",
		"credentials:\n  file: /etc/creds.yaml\n",
		"credentials:\n  age-key-file: key.txt\n",
		"notify:\n  url: ftp://bot/webhook\n",
		"notify:\n  channel: \"#ops\"\n",
	} {
		write(bad)
		if _, err := LoadConfig(dir); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestLoadConfigIgnoresUnknownSettings(t *testing.T) {
	dir := t.TempDir()
	in := "future: {on: true}\ndiscovery:\n  port: 9000\n  later: 1\n"
	if err := os.WriteFile(filepath.Join(dir, configName), []byte(in), 0600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadConfig(dir); err != nil || c.Discovery.Port != 9000 {
		t.Fatalf("%d, %v", c.Discovery.Port, err)
	}
}

func TestLoadConfigRejectsBadDNSTemplate(t *testing.T) {
	dir := t.TempDir()
	old := fallbackConfig
	t.Cleanup(func() { fallbackConfig = old })
	fallbackConfig = filepath.Join(dir, "etc.yml")
	for _, tc := range []struct {
		template string
		ok       bool
	}{{"(A,AAAA) $%s.example", true}, {"(A) fixed.example", false}, {"(A) $%s.%s", false}, {"(A) $%d", false}} {
		t.Setenv("DROVER_DNS_RRCLONE", tc.template)
		if _, err := LoadConfig(dir); (err == nil) != tc.ok {
			t.Fatalf("%q: %v", tc.template, err)
		}
	}
}

func TestLoadConfigDiscoveryPort(t *testing.T) {
	dir := t.TempDir()
	for in, want := range map[string]int{
		"":                           DefaultDiscoveryPort,
		"discovery: {port: 9000}\n":  9000,
		"discovery: {port: 70000}\n": -1,
		"peers: [srv-b]\n":           -1,
	} {
		if err := os.WriteFile(filepath.Join(dir, configName), []byte(in), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig(dir)
		if want < 0 && err == nil || want > 0 && (err != nil || c.Discovery.Port != want) {
			t.Errorf("%q: %d %v", in, c.Discovery.Port, err)
		}
	}
}

func TestLoadConfigDiscoveryTag(t *testing.T) {
	dir := t.TempDir()
	for in, want := range map[string]string{
		"":                               DefaultDiscoveryTag,
		"discovery: {tag: tag:stacks}\n": "tag:stacks",
		"discovery: {tag: drover}\n":     "",
		"discovery: {tag: \"tag:\"}\n":   "",
	} {
		if err := os.WriteFile(filepath.Join(dir, configName), []byte(in), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig(dir)
		if want == "" && err == nil || want != "" && (err != nil || c.Discovery.Tag != want) {
			t.Errorf("%q: %q %v", in, c.Discovery.Tag, err)
		}
	}
}

func TestLoadConfigWebPort(t *testing.T) {
	dir := t.TempDir()
	for in, want := range map[string]int{
		"":                     0,
		"web: {port: 7420}\n":  7420,
		"web: {port: 70000}\n": -1,
		"web: {port: 7419}\n":  -1,
		"web: {port: -1}\n":    -1,
	} {
		if err := os.WriteFile(filepath.Join(dir, configName), []byte(in), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig(dir)
		if want < 0 && err == nil || want >= 0 && (err != nil || c.Web.Port != want) {
			t.Errorf("%q: %d %v", in, c.Web.Port, err)
		}
	}
}

func TestLoadConfigWebServe(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, configName), []byte("web: {serve: true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(dir)
	if err != nil || !c.Web.Serve || c.Web.Port != 0 || c.Web.Service != DefaultWebService {
		t.Fatal(c.Web, err)
	}
	for in, ok := range map[string]bool{"ops": true, "a-1": true, "Ops": false, "-a": false, "svc:a": false, "a.b": false} {
		if err := os.WriteFile(filepath.Join(dir, configName), []byte("web: {serve: true, service: '"+in+"'}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if c, err := LoadConfig(dir); (err == nil) != ok || ok && c.Web.Service != in {
			t.Errorf("%q: %v %v", in, c.Web.Service, err)
		}
	}
}
