// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package secutil

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

const (
	// requireFIPS140Env makes tests fail, instead of adapting or skipping, when
	// the test binary was not built with GOFIPS140. CI sets it together with
	// GOFIPS140, so a change that silently drops FIPS 140-3 mode fails there.
	requireFIPS140Env = "REQUIRE_FIPS140"
	// fips140ChildEnv marks the re-executed test binary of TestCheckFIPS140.
	fips140ChildEnv = "SECUTIL_FIPS140_CHILD"
	// fips140ChildPrefix starts the line on which the re-executed test binary
	// prints the result of CheckFIPS140.
	fips140ChildPrefix = "CheckFIPS140:"
)

// logLine is what CheckFIPS140 logs, as a JSON handler writes it.
type logLine struct {
	Level         string `json:"level"`
	Msg           string `json:"msg"`
	ModuleVersion string `json:"module_version"`
	Err           string `json:"err"`
}

func requireFIPS140() bool {
	return os.Getenv(requireFIPS140Env) == "1"
}

func TestLogFIPS140(t *testing.T) {
	const moduleVersion = "v9.9.9"
	for _, tc := range []struct {
		doc                string
		builtWithGOFIPS140 bool
		enabled            bool
		want               logLine
		wantErr            error
	}{
		{
			doc:                "release build, mode on by default",
			builtWithGOFIPS140: true,
			enabled:            true,
			want:               logLine{Level: "INFO", Msg: FIPS140EnabledMsg, ModuleVersion: moduleVersion},
		},
		{
			doc:                "release build, mode turned off at run time",
			builtWithGOFIPS140: true,
			enabled:            false,
			want:               logLine{Level: "ERROR", Msg: fips140RefusedMsg, Err: ErrFIPS140Disabled.Error()},
			wantErr:            ErrFIPS140Disabled,
		},
		{
			doc:                "plain build, mode off by default",
			builtWithGOFIPS140: false,
			enabled:            false,
			want:               logLine{Level: "WARN", Msg: fips140NotEnabledMsg, ModuleVersion: moduleVersion},
		},
		{
			doc:                "plain build, mode turned on at run time",
			builtWithGOFIPS140: false,
			enabled:            true,
			want:               logLine{Level: "INFO", Msg: FIPS140EnabledMsg, ModuleVersion: moduleVersion},
		},
	} {
		t.Run(tc.doc, func(t *testing.T) {
			var buf bytes.Buffer
			err := logFIPS140(slog.New(slog.NewJSONHandler(&buf, nil)), tc.builtWithGOFIPS140, tc.enabled, moduleVersion)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("logFIPS140(%t, %t) = %v, want %v", tc.builtWithGOFIPS140, tc.enabled, err, tc.wantErr)
			}
			// Decoding fails if more than one line was logged.
			var got logLine
			if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
				t.Fatalf("the log output is not one JSON object: %v\n%s", err, buf.String())
			}
			if got != tc.want {
				t.Errorf("logged %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestBuiltWithGOFIPS140(t *testing.T) {
	for _, tc := range []struct {
		doc  string
		bi   *debug.BuildInfo
		want bool
	}{
		{doc: "no build information", bi: nil, want: false},
		{doc: "no setting", bi: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "CGO_ENABLED", Value: "0"}}}, want: false},
		{doc: "off", bi: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "GOFIPS140", Value: "off"}}}, want: false},
		{doc: "empty", bi: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "GOFIPS140", Value: ""}}}, want: false},
		{doc: "frozen module version", bi: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "CGO_ENABLED", Value: "0"}, {Key: "GOFIPS140", Value: "v1.26.0-cd900eea"}}}, want: true},
		{doc: "latest", bi: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "GOFIPS140", Value: "latest"}}}, want: true},
	} {
		t.Run(tc.doc, func(t *testing.T) {
			if got := builtWithGOFIPS140(tc.bi); got != tc.want {
				t.Errorf("builtWithGOFIPS140() = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestCheckFIPS140 runs CheckFIPS140 in real processes: it re-executes the test
// binary with FIPS 140-3 mode forced on and off through GODEBUG. This covers what
// the decision table cannot: that the Go runtime honors the override, and that
// the build information of the binary records GOFIPS140.
func TestCheckFIPS140(t *testing.T) {
	if os.Getenv(fips140ChildEnv) == "1" {
		err := CheckFIPS140(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
		fmt.Printf("%s %v\n", fips140ChildPrefix, err)
		return
	}

	bi, _ := debug.ReadBuildInfo()
	built := builtWithGOFIPS140(bi)
	if requireFIPS140() && !built {
		t.Fatalf("%s=1 but the test binary was not built with GOFIPS140", requireFIPS140Env)
	}
	t.Logf("test binary built with GOFIPS140: %t, module version %s", built, fips140.Version())

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	// Only a binary built with GOFIPS140 treats turning the mode off as an error.
	// Any other binary warns.
	wantOff := logLine{Level: "WARN", Msg: fips140NotEnabledMsg, ModuleVersion: fips140.Version()}
	var wantOffErr error
	if built {
		wantOff = logLine{Level: "ERROR", Msg: fips140RefusedMsg, Err: ErrFIPS140Disabled.Error()}
		wantOffErr = ErrFIPS140Disabled
	}
	for _, tc := range []struct {
		godebug string
		want    logLine
		wantErr error
	}{
		{godebug: "fips140=on", want: logLine{Level: "INFO", Msg: FIPS140EnabledMsg, ModuleVersion: fips140.Version()}},
		{godebug: "fips140=off", want: wantOff, wantErr: wantOffErr},
	} {
		t.Run(tc.godebug, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestCheckFIPS140$")
			cmd.Env = append(os.Environ(), fips140ChildEnv+"=1", "GODEBUG="+tc.godebug)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("re-execute test binary: %v\n%s", err, out)
			}

			// The child prints what CheckFIPS140 logs, and then what it returns.
			var logged []logLine
			var results []string
			for line := range strings.SplitSeq(string(out), "\n") {
				switch {
				case strings.HasPrefix(line, "{"):
					var l logLine
					if err := json.Unmarshal([]byte(line), &l); err != nil {
						t.Fatalf("decode log line %q: %v", line, err)
					}
					logged = append(logged, l)
				case strings.HasPrefix(line, fips140ChildPrefix):
					results = append(results, line)
				}
			}
			if len(logged) != 1 || logged[0] != tc.want {
				t.Errorf("with GODEBUG=%s, logged %+v, want one line: %+v\noutput:\n%s", tc.godebug, logged, tc.want, out)
			}
			wantResult := fmt.Sprintf("%s %v", fips140ChildPrefix, tc.wantErr)
			if len(results) != 1 || results[0] != wantResult {
				t.Errorf("with GODEBUG=%s, got results %q, want one: %q\noutput:\n%s", tc.godebug, results, wantResult, out)
			}
		})
	}
}

// TestFIPS140TLSPolicy pins the TLS behavior that FIPS 140-3 mode gives the
// binaries of this repository, none of which restricts crypto/tls on its own. A
// Go update that changes these defaults fails here.
func TestFIPS140TLSPolicy(t *testing.T) {
	if !fips140.Enabled() {
		if requireFIPS140() {
			t.Fatalf("%s=1 but FIPS 140-3 mode is not enabled in the test binary", requireFIPS140Env)
		}
		t.Skip("FIPS 140-3 mode is not enabled; run the tests with GOFIPS140=latest to cover the TLS policy")
	}

	cert, roots := newTestCertificate(t)
	// The server accepts everything crypto/tls can be configured to accept, so
	// that only the FIPS 140-3 policy restricts the handshakes below.
	serverConfig := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS10}

	for _, tc := range []struct {
		doc       string
		client    *tls.Config
		wantCurve tls.CurveID
		wantErr   bool
	}{
		{
			doc:       "the default key exchange is the post-quantum hybrid X25519MLKEM768",
			client:    &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
			wantCurve: tls.X25519MLKEM768,
		},
		{
			doc:       "a classical client that offers only P-256 connects",
			client:    &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.CurveP256}},
			wantCurve: tls.CurveP256,
		},
		{
			doc:     "X25519 alone is rejected",
			client:  &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519}},
			wantErr: true,
		},
		{
			doc:     "TLS 1.1 is rejected",
			client:  &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11},
			wantErr: true,
		},
	} {
		t.Run(tc.doc, func(t *testing.T) {
			state, err := handshake(t, serverConfig, tc.client)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("handshake succeeded with %s and curve %s, want an error", tls.VersionName(state.Version), state.CurveID)
				}
				return
			}
			if err != nil {
				t.Fatalf("handshake failed: %v", err)
			}
			if state.Version != tls.VersionTLS13 || state.CurveID != tc.wantCurve {
				t.Errorf("negotiated %s with %s, want %s with %s", tls.VersionName(state.Version), state.CurveID, tls.VersionName(tls.VersionTLS13), tc.wantCurve)
			}
		})
	}
}

// handshake runs a TLS handshake between a server and a client over a loopback
// connection and returns the client's view of the connection.
func handshake(t *testing.T, serverConfig, clientConfig *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		serverErr <- tls.Server(conn, serverConfig).HandshakeContext(ctx)
	}()

	conn, err := (&tls.Dialer{Config: clientConfig}).DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		// Unblock the server if the client gave up before connecting.
		_ = ln.Close()
		return tls.ConnectionState{}, errors.Join(err, <-serverErr)
	}
	defer conn.Close()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		t.Fatalf("unexpected connection type %T", conn)
	}
	return tlsConn.ConnectionState(), <-serverErr
}

// newTestCertificate returns a self-signed server certificate for 127.0.0.1
// and a pool that trusts it.
func newTestCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "secutil test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots
}
