package main

import (
	"github.com/no7mks/mdf/internal/forge"
	"github.com/no7mks/mdf/internal/gitprobe"
	"github.com/no7mks/mdf/internal/pr"
)

func init() {
	Register(newNextCommand(prWatchDeps{
		Runner: forge.OSExecRunner{},
		Git:    gitprobe.ExecGitRunner{},
		Clock:  pr.RealClock{},
	}))
}

func newNextCommand(deps prWatchDeps) Command {
	return Command{
		Name:    "next",
		Group:   "delivery",
		Summary: "按唯一 route.Evaluate() 读取当前缺口并单步推进下一阶段（等价 deliver --once）",
		Usage:   "mdf next [--against <ref>] [--yolo] [--pre-finish-handled] [--sudo <reason>] [--hypothesis <text>]",
		Run: func(ctx *Context, args []string) error {
			return runDeliver(ctx, args, true, deps)
		},
	}
}
