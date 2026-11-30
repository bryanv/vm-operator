// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/golangci/plugin-module-register/register"
	"go.uber.org/nilaway"
	"go.uber.org/nilaway/config"
	"golang.org/x/tools/go/analysis"
)

// nilawaySettings mirrors the subset of NilAway's analyzer flags that can be
// configured through golangci-lint's `linters.settings.custom.<name>.settings`
// block. The field names match NilAway's own flag names.
type nilawaySettings struct {
	IncludePkgs               string `json:"include-pkgs"`
	ExcludePkgs               string `json:"exclude-pkgs"`
	ExcludeFileDocStrings     string `json:"exclude-file-docstrings"`
	ExcludeTestFiles          *bool  `json:"exclude-test-files"`
	PrettyPrint               *bool  `json:"pretty-print"`
	GroupErrorMessages        *bool  `json:"group-error-messages"`
	ExperimentalStructInit    *bool  `json:"experimental-struct-init"`
	ExperimentalStructInitV2  *bool  `json:"experimental-struct-init-v2"`
	ExperimentalAnonymousFunc *bool  `json:"experimental-anonymous-function"`
	PrintFullFilePath         *bool  `json:"print-full-file-path"`
}

type nilawayPlugin struct {
	settings nilawaySettings
}

func newNilawayPlugin(conf any) (register.LinterPlugin, error) {
	var settings nilawaySettings

	// golangci-lint passes an empty map when no settings are provided; only
	// decode when the user actually configured something.
	if raw, ok := conf.(map[string]any); ok && len(raw) > 0 {
		var err error
		settings, err = register.DecodeSettings[nilawaySettings](conf)
		if err != nil {
			return nil, fmt.Errorf("nilaway settings: %w", err)
		}
	}

	return &nilawayPlugin{settings: settings}, nil
}

// BuildAnalyzers returns NilAway's top-level analyzer. Its dependency graph
// pulls in the "nilaway_config" pseudo-analyzer, which is where the flags
// configured below are read from.
func (p *nilawayPlugin) BuildAnalyzers() ([]*analysis.Analyzer, error) {
	if err := p.applySettings(); err != nil {
		return nil, err
	}
	return []*analysis.Analyzer{nilaway.Analyzer}, nil
}

func (p *nilawayPlugin) GetLoadMode() string {
	return register.LoadModeTypesInfo
}

func (p *nilawayPlugin) applySettings() error {
	flags := map[string]string{}

	if p.settings.IncludePkgs != "" {
		flags[config.IncludePkgsFlag] = p.settings.IncludePkgs
	}
	if p.settings.ExcludePkgs != "" {
		flags[config.ExcludePkgsFlag] = p.settings.ExcludePkgs
	}
	if p.settings.ExcludeFileDocStrings != "" {
		flags[config.ExcludeFileDocStringsFlag] = p.settings.ExcludeFileDocStrings
	}
	for name, b := range map[string]*bool{
		config.ExcludeTestFilesFlag:               p.settings.ExcludeTestFiles,
		config.PrettyPrintFlag:                    p.settings.PrettyPrint,
		config.GroupErrorMessagesFlag:             p.settings.GroupErrorMessages,
		config.ExperimentalStructInitEnableFlag:   p.settings.ExperimentalStructInit,
		config.ExperimentalStructInitV2EnableFlag: p.settings.ExperimentalStructInitV2,
		config.ExperimentalAnonymousFunctionFlag:  p.settings.ExperimentalAnonymousFunc,
		config.PrintFullFilePathFlag:              p.settings.PrintFullFilePath,
	} {
		if b != nil {
			flags[name] = fmt.Sprintf("%t", *b)
		}
	}

	for name, value := range flags {
		if err := config.Analyzer.Flags.Set(name, value); err != nil {
			return fmt.Errorf("setting nilaway flag %q: %w", name, err)
		}
	}

	return nil
}
