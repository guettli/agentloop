package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/guettli/agentloop/internal/devcontainersshd"
)

// devcontainerSSHDCmd is the first argument that selects the sshd step of a
// devcontainer prebuild Pod (internal; the daemon writes it into the Pods it
// creates): `agentloop devcontainer-sshd WORKSPACE` adds the agentloop-sshd
// feature to the checkout's devcontainer before envbuilder builds it (see
// package devcontainersshd). Like envbuilder-build, main dispatches it before
// cobra and before logging and tracing setup.
const devcontainerSSHDCmd = devcontainersshd.Command

// runDevcontainerSSHD runs the step for args (what follows the command name)
// and returns the process exit code.
func runDevcontainerSSHD(args []string) int {
	if len(args) != 1 {
		fmt.Fprintf(os.Stderr, "usage: agentloop %s WORKSPACE\n", devcontainerSSHDCmd)
		return 2
	}
	path, err := devcontainersshd.Inject(args[0], devcontainersshd.OptionsFromEnv())
	var skip *devcontainersshd.SkipError
	if errors.As(err, &skip) {
		// envbuilder builds without devcontainer.json; so does the prebuild,
		// and the image has no sshd.
		fmt.Fprintln(os.Stderr, err)
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "added the %s feature to %s\n", devcontainersshd.FeatureRef, path)
	return 0
}
