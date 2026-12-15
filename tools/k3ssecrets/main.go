// Command k3ssecrets writes a K3s cluster's root of trust: the CAs the first
// server seeds itself from and the admin certificate the kubeconfig carries.
//
// It prints the bundle as JSON on stdout and refuses a terminal, as
// tools/secrets does: `task cluster-k3s:secrets` pipes it straight into the
// stack's encrypted config.
package main

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/secretout"
)

const usage = "usage: k3ssecrets generate <cluster name> | k3ssecrets renew-admin < bundle.json"

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, secretout.IsTerminal(), time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer, terminal bool, now time.Time) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}

	var (
		bundle *clusterspec.K3sSecrets
		err    error
	)

	switch {
	case args[0] == "generate" && len(args) == 2:
		if terminal {
			return refuse()
		}

		cluster := args[len(args)-1]
		bundle, err = clusterspec.GenerateK3sSecrets(cluster, now)
	case args[0] == "renew-admin" && len(args) == 1:
		if terminal {
			return refuse()
		}

		bundle, err = renew(in, now)
	default:
		return fmt.Errorf("%s", usage)
	}

	if err != nil {
		return err
	}

	raw, err := bundle.JSON()
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(out, raw)

	return err
}

// renew reads an existing bundle and issues a new admin certificate from its
// client CA, keeping every CA: a new CA would be a new cluster.
func renew(in io.Reader, now time.Time) (*clusterspec.K3sSecrets, error) {
	raw, err := io.ReadAll(in)
	if err != nil {
		return nil, fmt.Errorf("read bundle: %w", err)
	}

	bundle, err := clusterspec.ParseK3sSecrets(string(raw))
	if err != nil {
		return nil, err
	}

	if err := bundle.RenewAdmin(now); err != nil {
		return nil, err
	}

	return bundle, nil
}

func refuse() error {
	return secretout.Refuse("the cluster's certificate authority",
		"task cluster-k3s:secrets stack=<stack>",
		"hetzner/<stack>/k3s-secrets")
}
