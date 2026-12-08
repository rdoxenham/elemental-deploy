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

// Package cli is the elemental3-deploy command line. It is meant to run as
// "elemental3 deploy" once elemental3 dispatches unknown commands to elemental3-<name>
// binaries, and works standalone until then.
package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/suse/elemental/v3/pkg/log"
	elementalversion "github.com/suse/elemental/v3/version"

	"github.com/suse/elemental-deploy/internal/deploy"
	_ "github.com/suse/elemental-deploy/internal/providers/aws"
	_ "github.com/suse/elemental-deploy/internal/providers/capi"
	_ "github.com/suse/elemental-deploy/internal/providers/gcp"
	_ "github.com/suse/elemental-deploy/internal/providers/libvirt"
	_ "github.com/suse/elemental-deploy/internal/providers/metal3"
	_ "github.com/suse/elemental-deploy/internal/providers/nico"
	_ "github.com/suse/elemental-deploy/internal/providers/oci"
	"github.com/suse/elemental-deploy/internal/spec"
)

const Name = "elemental3-deploy"

func New(version string) *cli.Command {
	return &cli.Command{
		Name:  Name,
		Usage: "Deploy clusters on cloud providers from an Elemental configuration directory",
		Description: "Creates the infrastructure with Terraform or OpenTofu, renders the configuration as Ignition " +
			"with 'elemental3 render' and boots prebuilt Elemental images with it.",
		Commands: []*cli.Command{
			initCommand(),
			runCommand("plan", "Check the configuration and show the infrastructure changes", (*deploy.Deployment).Plan),
			runCommand("apply", "Create or update the cluster", (*deploy.Deployment).Apply),
			runCommand("destroy", "Delete the cluster", (*deploy.Deployment).Destroy),
			kubeconfigCommand(),
			watchCommand(),
			imageCommand(),
			versionCommand(version),
		},
	}
}

func configDirFlag() cli.Flag {
	return &cli.StringFlag{
		Name:    "config-dir",
		Aliases: []string{"c"},
		Usage:   "Elemental configuration directory with a " + spec.FileName,
		Value:   ".",
	}
}

func runCommand(name, usage string, run func(*deploy.Deployment, context.Context) error) *cli.Command {
	flags := []cli.Flag{
		configDirFlag(),
		&cli.StringFlag{Name: "state-dir", Usage: "Terraform state and cluster token (default: $XDG_STATE_HOME/elemental-deploy/<cluster>)"},
		debugFlag(),
	}
	if name != "plan" {
		flags = append(flags, &cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "Do not ask for confirmation"})
	}
	if name == "apply" {
		flags = append(flags,
			&cli.BoolFlag{Name: "rebuild", Usage: "Build the image again (image.mode: build), e.g. after a failed build"},
			&cli.BoolFlag{Name: "dry-run", Usage: "Render templates without applying them (capi provider)"},
			&cli.StringFlag{Name: "output", Aliases: []string{"o"}, Usage: "Write rendered templates to this file (capi provider)"},
			&cli.BoolFlag{Name: "watch", Aliases: []string{"wait"}, Usage: "Follow the cluster until it is usable (as the watch command)"},
			&cli.DurationFlag{Name: "watch-timeout", Aliases: []string{"wait-timeout"}, Usage: "Give up watching after this long", Value: 45 * time.Minute},
		)
	}
	if name == "plan" {
		flags = append(flags,
			&cli.BoolFlag{Name: "dry-run", Usage: "Skip live management cluster checks (capi provider)"},
		)
	}
	return &cli.Command{
		Name:  name,
		Usage: usage,
		Flags: flags,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			logger := newLogger(cmd)
			d, err := deploy.Load(deploy.Options{
				ConfigDir:    cmd.String("config-dir"),
				StateDir:     cmd.String("state-dir"),
				AutoApprove:  cmd.Bool("yes"),
				DryRun:       cmd.Bool("dry-run"),
				OutputPath:   cmd.String("output"),
				Rebuild:      cmd.Bool("rebuild"),
				Watch:        cmd.Bool("watch"),
				WatchTimeout: cmd.Duration("watch-timeout"),
				Logger:       logger,
				Stdin:        os.Stdin,
				Stdout:       os.Stdout,
				Stderr:       os.Stderr,
			})
			if err != nil {
				return err
			}
			return run(d, ctx)
		},
	}
}

func watchCommand() *cli.Command {
	return &cli.Command{
		Name:  "watch",
		Usage: "Follow the cluster until it is usable",
		Description: "Checks, from this machine with the cluster's admin credentials, that the Kubernetes API answers, " +
			"every node is Ready, every chart enabled in release.yaml is installed and Rancher, if enabled, answers. " +
			"Reports changes only; exits when the cluster is usable, or with an error after --timeout.",
		Flags: []cli.Flag{
			configDirFlag(),
			&cli.StringFlag{Name: "state-dir", Usage: "Terraform state and cluster secrets (default: $XDG_STATE_HOME/elemental-deploy/<cluster>)"},
			&cli.DurationFlag{Name: "timeout", Usage: "Give up after this long", Value: 45 * time.Minute},
			debugFlag(),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			d, err := deploy.Load(deploy.Options{
				ConfigDir: cmd.String("config-dir"),
				StateDir:  cmd.String("state-dir"),
				Logger:    newLogger(cmd),
				Stdout:    os.Stderr,
				Stderr:    os.Stderr,
			})
			if err != nil {
				return err
			}
			return d.Watch(ctx, cmd.Duration("timeout"))
		},
	}
}

func kubeconfigCommand() *cli.Command {
	return &cli.Command{
		Name:  "kubeconfig",
		Usage: "Print a cluster-admin kubeconfig for the cluster",
		Description: "Signs a client certificate with the cluster's CA, kept in the state directory: no access to the " +
			"nodes is needed. The kubeconfig reaches the Kubernetes API at its public address (network.apiCIDRs on " +
			"cloud providers). It grants full control of the cluster: keep it private.",
		Flags: []cli.Flag{
			configDirFlag(),
			&cli.StringFlag{Name: "state-dir", Usage: "Terraform state and cluster secrets (default: $XDG_STATE_HOME/elemental-deploy/<cluster>)"},
			&cli.StringFlag{Name: "output", Aliases: []string{"o"}, Usage: "Write to this file (mode 0600) instead of standard output"},
			&cli.BoolFlag{Name: "force", Usage: "Overwrite the --output file"},
			debugFlag(),
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			d, err := deploy.Load(deploy.Options{
				ConfigDir: cmd.String("config-dir"),
				StateDir:  cmd.String("state-dir"),
				Logger:    newLogger(cmd),
				Stdout:    os.Stderr, // Terraform output must not mix with the kubeconfig
				Stderr:    os.Stderr,
			})
			if err != nil {
				return err
			}
			path := cmd.String("output")
			if path == "" {
				return d.Kubeconfig(ctx, os.Stdout)
			}
			flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
			if cmd.Bool("force") {
				flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
			}
			f, err := os.OpenFile(path, flags, 0o600)
			if err != nil {
				if os.IsExist(err) {
					return fmt.Errorf("%s exists, use --force to overwrite it", path)
				}
				return err
			}
			defer func() { _ = f.Close() }()
			if err := f.Chmod(0o600); err != nil {
				return err
			}
			if err := d.Kubeconfig(ctx, f); err != nil {
				_ = os.Remove(path)
				return err
			}
			fmt.Fprintf(os.Stderr, "Wrote %s\n", path)
			return nil
		},
	}
}

func versionCommand(version string) *cli.Command {
	return &cli.Command{
		Name:  "version",
		Usage: "Print the version and the Elemental version it renders with",
		Action: func(context.Context, *cli.Command) error {
			fmt.Printf("%s %s\n", Name, version)
			// The image must be built with the same Elemental version (see Makefile).
			fmt.Printf("elemental %s\n", elementalversion.Version())
			return nil
		},
	}
}

func debugFlag() cli.Flag {
	return &cli.BoolFlag{Name: "debug", Usage: "Set logging at debug level"}
}

// newLogger logs like elemental3 does.
func newLogger(cmd *cli.Command) log.Logger {
	logger := log.New()
	if cmd.Bool("debug") {
		logger.SetLevel(log.DebugLevel())
	}
	return logger
}
