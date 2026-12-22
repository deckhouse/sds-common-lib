/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package crdtest

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// unpack writes files to dir the way setup-envtest does, except for the last
// step: making the directory read-only.
func unpack(t *testing.T, dir string, files ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func finishUnpacking(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o555); err != nil { //nolint:gosec // the mode setup-envtest sets
		t.Fatal(err)
	}
	// Otherwise t.TempDir cannot be removed.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) //nolint:gosec // a directory has to be searchable
}

func TestInstalledAssets(t *testing.T) {
	root := t.TempDir()
	platform := "-" + runtime.GOOS + "-" + runtime.GOARCH
	install := func(name string, files ...string) {
		dir := filepath.Join(root, name)
		unpack(t, dir, files...)
		finishUnpacking(t, dir)
	}
	install("1.30.3"+platform, assetNames...)
	install("1.33.2"+platform, assetNames...)
	install("1.33.10"+platform, assetNames...)
	install("1.33.11"+platform, "etcd", "kube-apiserver")
	install("1.33.12-plan9-mips", assetNames...)
	install("1.33.13-rc.1"+platform, assetNames...)
	install("1.3.0"+platform, assetNames...)
	unpack(t, filepath.Join(root, "1.33.14"+platform), assetNames...)

	for version, want := range map[string]string{
		"1.30.3":  "1.30.3" + platform,
		"v1.30.3": "",
		"1.33.x":  "1.33.10" + platform,
		"1.3.x":   "1.3.0" + platform,
		"1.30.4":  "",
		"1.33.11": "",
		"1.33.14": "",
		"1.34.x":  "",
		"1.33":    "",
		"1.33.x!": "",
		"latest":  "",
	} {
		if want != "" {
			want = filepath.Join(root, want)
		}
		if got := installedAssets(root, version); got != want {
			t.Errorf("%s: got %q, want %q", version, got, want)
		}
	}

	if got := installedAssets(filepath.Join(root, "missing"), "1.33.x"); got != "" {
		t.Errorf("missing store: got %q", got)
	}
}

// fakeGo puts a `go` command first in PATH that fails until its succeedOn-th
// run, and points the setup-envtest store at an empty directory. A successful
// run prints the directory of version 1.30.9 in that store, which the test has
// to fill. It returns the store and a function listing the arguments of every
// run.
func fakeGo(t *testing.T, succeedOn int) (string, func() []string) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv(AssetsEnv, "")
	t.Setenv(KubernetesVersionEnv, "")

	delay := setupEnvtestRetryDelay
	setupEnvtestRetryDelay = 0
	t.Cleanup(func() { setupEnvtestRetryDelay = delay })

	store, err := envtest.SetupEnvtestDefaultBinaryAssetsDirectory()
	if err != nil {
		t.Fatal(err)
	}

	calls := filepath.Join(home, "calls")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
[ "$(grep -c "" %q)" -ge %d ] || { echo "proxy timeout" >&2; exit 1; }
echo %q
`, calls, calls, succeedOn, downloadDir(store))
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o700); err != nil { //nolint:gosec // it has to be executable
		t.Fatal(err)
	}
	return store, func() []string {
		data, err := os.ReadFile(calls)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

func downloadDir(store string) string {
	return filepath.Join(store, "1.30.9-"+runtime.GOOS+"-"+runtime.GOARCH)
}

func installFake(t *testing.T, store, version string) string {
	t.Helper()
	dir := filepath.Join(store, version+"-"+runtime.GOOS+"-"+runtime.GOARCH)
	unpack(t, dir, assetNames...)
	finishUnpacking(t, dir)
	return dir
}

func TestAssetsDirInstalled(t *testing.T) {
	store, calls := fakeGo(t, 1)
	byDefault := installFake(t, store, "1.33.0")
	byOption := installFake(t, store, "1.30.3")
	byEnv := installFake(t, store, "1.31.0")

	check := func(version, want string) {
		t.Helper()
		if got, err := assetsDir(version); err != nil || got != want {
			t.Errorf("%q: got %q, %v, want %q", version, got, err, want)
		}
	}
	check("", byDefault)
	check("1.30.x", byOption)
	t.Setenv(KubernetesVersionEnv, "1.31.x")
	check("1.30.x", byEnv)
	t.Setenv(AssetsEnv, "/assets")
	check("1.30.x", "/assets")

	if got := calls(); got != nil {
		t.Errorf("go was run: %q", got)
	}
}

func TestAssetsDirRetriesDownload(t *testing.T) {
	store, calls := fakeGo(t, 3)
	want := installFake(t, store, "1.30.9")
	// The lookup leaves this selector to setup-envtest.
	got, err := assetsDir("~1.30.1")
	if err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
	if n := len(calls()); n != 3 {
		t.Errorf("%d runs, want 3", n)
	}
	if want := "run " + setupEnvtest + " use ~1.30.1 -p path"; calls()[0] != want {
		t.Errorf("ran %q, want %q", calls()[0], want)
	}
}

func TestAssetsDirGivesUp(t *testing.T) {
	_, calls := fakeGo(t, 100)
	_, err := assetsDir("1.30.x")
	if err == nil || !strings.Contains(err.Error(), "proxy timeout") {
		t.Fatalf("got %v, want the error of setup-envtest", err)
	}
	if n := len(calls()); n != setupEnvtestAttempts {
		t.Errorf("%d runs, want %d", n, setupEnvtestAttempts)
	}
}

func TestAssetsDirIncomplete(t *testing.T) {
	store, calls := fakeGo(t, 1)
	dir := downloadDir(store)
	unpack(t, dir, assetNames...)

	_, err := assetsDir("1.30.x")
	if err == nil || !strings.Contains(err.Error(), dir+" is not completely unpacked") {
		t.Fatalf("got %v, want an error naming %s", err, dir)
	}
	if n := len(calls()); n != setupEnvtestAttempts {
		t.Errorf("%d runs, want %d", n, setupEnvtestAttempts)
	}
}

func TestAssetsDirWaitsForAnotherProcess(t *testing.T) {
	store, calls := fakeGo(t, 1)
	dir := downloadDir(store)
	unpack(t, dir, assetNames...)

	setupEnvtestRetryDelay = 500 * time.Millisecond
	unpacked := make(chan struct{})
	go func() {
		defer close(unpacked)
		for len(calls()) == 0 {
			time.Sleep(time.Millisecond)
		}
		_ = os.Chmod(dir, 0o555) //nolint:gosec // the mode setup-envtest sets
	}()
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) //nolint:gosec // a directory has to be searchable

	got, err := assetsDir("1.30.x")
	<-unpacked
	if err != nil || got != dir {
		t.Fatalf("got %q, %v, want %q", got, err, dir)
	}
	if n := len(calls()); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
}
