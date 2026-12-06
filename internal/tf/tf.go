/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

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

// Package tf runs Terraform or OpenTofu on a root module embedded in this binary.
package tf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// VarsFile holds the variables elemental3-deploy passes to a root module. It can contain
// secrets (rendered user data), like the state next to it.
const VarsFile = "elemental-deploy.auto.tfvars.json"

// FindBinary returns $TF_BIN, else terraform, else tofu from PATH.
func FindBinary() (string, error) {
	if bin := os.Getenv("TF_BIN"); bin != "" {
		return exec.LookPath(bin)
	}
	for _, name := range []string{"terraform", "tofu"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("neither terraform nor tofu found in PATH; install one or set TF_BIN")
}

// Root is a root module in a working directory, with its local state.
type Root struct {
	Bin string
	Dir string
	// Env is added to the environment of Terraform (and of what it runs, e.g. local-exec).
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// moduleFile reports whether a file belongs to a root module: Terraform files and the
// templates they render.
func moduleFile(name string) bool {
	return strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tftpl")
}

// Extract replaces the module files of r.Dir with those of src, keeping the state and the
// provider cache.
func (r Root) Extract(src fs.FS) error {
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(r.Dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() && moduleFile(e.Name()) {
			if err := os.Remove(filepath.Join(r.Dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return fs.WalkDir(src, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !moduleFile(path) {
			return err
		}
		data, err := fs.ReadFile(src, path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(r.Dir, filepath.Base(path)), data, 0o600)
	})
}

// WriteVars writes the root module's variables, readable by the owner only.
func (r Root) WriteVars(vars any) error {
	data, err := json.MarshalIndent(vars, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.Dir, VarsFile), data, 0o600)
}

// HasState reports whether the root module manages any resources: never applied, or
// destroyed (Terraform keeps an empty state file then), is false.
func (r Root) HasState() bool {
	data, err := os.ReadFile(filepath.Join(r.Dir, "terraform.tfstate"))
	if err != nil {
		return false
	}
	var state struct {
		Resources []json.RawMessage `json:"resources"`
	}
	return json.Unmarshal(data, &state) == nil && len(state.Resources) > 0
}

func (r Root) Init(ctx context.Context) error {
	return r.run(ctx, "init", "-input=false")
}

func (r Root) Plan(ctx context.Context) error {
	return r.run(ctx, "plan", "-input=false")
}

// Apply asks for confirmation on the terminal unless autoApprove is set.
func (r Root) Apply(ctx context.Context, autoApprove bool) error {
	args := []string{"apply", "-input=false"}
	if autoApprove {
		args = append(args, "-auto-approve")
	}
	return r.run(ctx, args...)
}

// Destroy asks for confirmation on the terminal unless autoApprove is set.
func (r Root) Destroy(ctx context.Context, autoApprove bool) error {
	args := []string{"destroy", "-input=false"}
	if autoApprove {
		args = append(args, "-auto-approve")
	}
	return r.run(ctx, args...)
}

// Outputs returns the root module's output values.
func (r Root) Outputs(ctx context.Context) (map[string]json.RawMessage, error) {
	var stdout bytes.Buffer
	cmd := r.command(ctx, "output", "-json")
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s output: %w", filepath.Base(r.Bin), err)
	}
	return ParseOutputs(stdout.Bytes())
}

// ParseOutputs reads the output of "terraform output -json".
func ParseOutputs(data []byte) (map[string]json.RawMessage, error) {
	var raw map[string]struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing outputs: %w", err)
	}
	out := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		out[k] = v.Value
	}
	return out, nil
}

func (r Root) run(ctx context.Context, args ...string) error {
	cmd := r.command(ctx, args...)
	cmd.Stdin = r.Stdin
	cmd.Stdout = r.Stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s in %s: %w", filepath.Base(r.Bin), args[0], r.Dir, err)
	}
	return nil
}

func (r Root) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.Bin, args...)
	// On Ctrl-C the terminal interrupts Terraform itself, which then stops cleanly and
	// saves its state. A second signal from here would make it abort, so wait instead.
	cmd.Cancel = func() error { return nil }
	cmd.Dir = r.Dir
	cmd.Stderr = r.Stderr
	cmd.Env = append(append(os.Environ(), "TF_IN_AUTOMATION=1"), r.Env...)
	return cmd
}
