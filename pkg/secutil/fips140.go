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
	"runtime/debug"
)

// Messages that binaries log for the result of CheckFIPS140. Tests and the image
// verification script match on them, so every binary logs them verbatim.
const (
	// FIPS140EnabledMsg is logged, together with the module version, when FIPS
	// 140-3 mode is enabled.
	FIPS140EnabledMsg = "FIPS 140-3 mode is enabled"
	// FIPS140NotEnabledMsg is logged when FIPS 140-3 mode is not enabled in a
	// binary that was built without GOFIPS140.
	FIPS140NotEnabledMsg = "FIPS 140-3 mode is not enabled; this is not a release build"
	// FIPS140RefusedMsg is logged, together with the error, before a binary exits
	// because CheckFIPS140 returned an error.
	FIPS140RefusedMsg = "Refusing to start"
)

// ErrFIPS140Disabled is returned by CheckFIPS140 when a binary that was built
// with GOFIPS140 runs with FIPS 140-3 mode off.
var ErrFIPS140Disabled = errors.New("binary was built with GOFIPS140 but FIPS 140-3 mode is off; remove fips140=off from GODEBUG")

// CheckFIPS140 reports whether the Go Cryptographic Module operates in FIPS
// 140-3 mode in this process, and the version of the module in the binary.
//
// It returns ErrFIPS140Disabled only when the binary was built with GOFIPS140,
// as release images are, and the mode is nevertheless off. GOFIPS140 makes FIPS
// 140-3 mode the default of a binary, so that only happens when GODEBUG turns
// the mode off at run time. Binaries built without GOFIPS140, such as those
// from go run, never get an error.
func CheckFIPS140() (enabled bool, moduleVersion string, err error) {
	enabled, moduleVersion = fips140.Enabled(), fips140.Version()
	// The build information is nil when it is unavailable, which is treated like
	// a build without GOFIPS140.
	bi, _ := debug.ReadBuildInfo()
	return enabled, moduleVersion, checkFIPS140(builtWithGOFIPS140(bi), enabled)
}

// checkFIPS140 is the decision of CheckFIPS140.
func checkFIPS140(builtWithGOFIPS140, enabled bool) error {
	if builtWithGOFIPS140 && !enabled {
		return ErrFIPS140Disabled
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
