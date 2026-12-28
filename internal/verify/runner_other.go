//go:build !unix

package verify

import "os/exec"

func configureCommandProcessGroup(_ *exec.Cmd) {}
