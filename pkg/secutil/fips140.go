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
	"crypto/fips140"
	"errors"
	"log/slog"
	"runtime/debug"
)

// FIPS140EnabledMsg is the message that CheckFIPS140 logs, together with the
// version of the Go Cryptographic Module, when FIPS 140-3 mode is enabled.
// Tests and hack/verify-fips-images.sh match on it.
const FIPS140EnabledMsg = "FIPS 140-3 mode is enabled"

const (
	// fips140NotEnabledMsg is logged when FIPS 140-3 mode is not enabled in a
	// binary that was built without GOFIPS140.
	fips140NotEnabledMsg = "FIPS 140-3 mode is not enabled; this is not a release build"
	// fips140RefusedMsg is logged, together with ErrFIPS140Disabled, when a
	// binary that was built with GOFIPS140 runs with FIPS 140-3 mode off.
	// hack/verify-fips-images.sh matches on it.
	fips140RefusedMsg = "Refusing to start"
	// fips140ModuleVersionKey is the log key of the module version.
	fips140ModuleVersionKey = "module_version"
)

// ErrFIPS140Disabled is returned by CheckFIPS140 when a binary that was built
// with GOFIPS140 runs with FIPS 140-3 mode off.
var ErrFIPS140Disabled = errors.New("binary was built with GOFIPS140 but FIPS 140-3 mode is off; remove fips140=off from GODEBUG")

// CheckFIPS140 logs whether the Go Cryptographic Module operates in FIPS 140-3
// mode in this process, together with the version of the module in the binary.
//
// It returns ErrFIPS140Disabled, after logging it, only when the binary was
// built with GOFIPS140, as release images are, and the mode is nevertheless
// off. GOFIPS140 makes FIPS 140-3 mode the default of a binary, so that only
// happens when GODEBUG turns the mode off at run time. A service has to exit
// when it gets the error. Binaries built without GOFIPS140, such as those from
// go run, never get an error.
func CheckFIPS140(logger *slog.Logger) error {
	// The build information is nil when it is unavailable, which is treated like
	// a build without GOFIPS140.
	bi, _ := debug.ReadBuildInfo()
	return logFIPS140(logger, builtWithGOFIPS140(bi), fips140.Enabled(), fips140.Version())
}

// logFIPS140 is the decision of CheckFIPS140.
func logFIPS140(logger *slog.Logger, builtWithGOFIPS140, enabled bool, moduleVersion string) error {
	switch {
	case enabled:
		logger.Info(FIPS140EnabledMsg, fips140ModuleVersionKey, moduleVersion)
	case builtWithGOFIPS140:
		logger.Error(fips140RefusedMsg, "err", ErrFIPS140Disabled)
		return ErrFIPS140Disabled
	default:
		logger.Warn(fips140NotEnabledMsg, fips140ModuleVersionKey, moduleVersion)
	}
	return nil
}

// builtWithGOFIPS140 reports whether the build information records a GOFIPS140
// setting that selects a Go Cryptographic Module version.
func builtWithGOFIPS140(bi *debug.BuildInfo) bool {
	if bi == nil {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "GOFIPS140" {
			return s.Value != "" && s.Value != "off"
		}
	}
	return false
}
