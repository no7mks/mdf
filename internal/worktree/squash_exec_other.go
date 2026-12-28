//go:build !unix

package worktree

import "os/exec"

func configureLSRemoteCmd(cmd *exec.Cmd) {}
