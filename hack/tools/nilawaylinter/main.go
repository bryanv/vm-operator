// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Package main builds a golangci-lint binary with NilAway wired in as a
// module plugin. golangci-lint does not bundle NilAway, so this small
// wrapper registers NilAway's analyzer through the
// github.com/golangci/plugin-module-register registry and then delegates to
// the standard golangci-lint command machinery.
//
// It is intentionally built from the same golangci-lint version as the
// regular golangci-lint tool (see ../go.mod) so both binaries behave
// identically apart from the extra linter.
package main

import (
	"cmp"
	"fmt"
	"os"
	"regexp"
	"runtime/debug"
	"strings"

	"github.com/golangci/golangci-lint/v2/pkg/commands"
	"github.com/golangci/golangci-lint/v2/pkg/exitcodes"
	"github.com/golangci/plugin-module-register/register"
)

const pluginName = "nilaway"

var version = "unknown"

func init() {
	register.Plugin(pluginName, newNilawayPlugin)
}

func main() {
	info := createBuildInfo()

	if err := commands.Execute(info); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "The command is terminated due to an error: %v\n", err)
		os.Exit(exitcodes.Failure)
	}
}

func createBuildInfo() commands.BuildInfo {
	info := commands.BuildInfo{
		Version: version + "+nilaway",
	}

	buildInfo, available := debug.ReadBuildInfo()
	if !available {
		return info
	}

	info.GoVersion = buildInfo.GoVersion

	if matched, _ := regexp.MatchString(`v\d+\.\d+\.\d+`, buildInfo.Main.Version); matched {
		info.Version = strings.TrimPrefix(buildInfo.Main.Version, "v") + "+nilaway"
	}

	var revision string
	var modified string
	for _, setting := range buildInfo.Settings {
		// The `vcs.xxx` information is only available with `go build`.
		// This information is not available with `go install` or `go run`.
		switch setting.Key {
		case "vcs.time":
			info.Date = setting.Value
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value
		}
	}

	info.Date = cmp.Or(info.Date, "(unknown)")
	info.Commit = fmt.Sprintf("(%s, modified: %s, mod sum: %q)",
		cmp.Or(revision, "unknown"), cmp.Or(modified, "?"), buildInfo.Main.Sum)

	return info
}
