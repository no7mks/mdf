package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// Context holds the I/O streams, optional working directory, and command registry passed to a command handler.
type Context struct {
	Stdout   io.Writer
	Stderr   io.Writer
	WorkDir  string
	Registry *Registry
}

// Command describes a single top-level CLI subcommand.
type Command struct {
	Name    string
	Group   string
	Summary string
	Usage   string
	Hidden  bool
	Run     func(ctx *Context, args []string) error
}

// Registry stores top-level commands for deterministic O(1) dispatch.
type Registry struct {
	commands map[string]Command
}

// NewRegistry returns an empty command registry.
func NewRegistry() *Registry {
	return &Registry{
		commands: make(map[string]Command),
	}
}

// Register adds cmd to the registry, panicking on invalid or duplicate entries.
func (r *Registry) Register(cmd Command) {
	if strings.TrimSpace(cmd.Name) == "" {
		panic("mdf: command name must not be empty")
	}
	if cmd.Run == nil {
		panic(fmt.Sprintf("mdf: command %q must define a Run handler", cmd.Name))
	}
	if _, exists := r.commands[cmd.Name]; exists {
		panic(fmt.Sprintf("mdf: duplicate command %q", cmd.Name))
	}
	r.commands[cmd.Name] = cmd
}

// Lookup finds a registered command by exact name.
func (r *Registry) Lookup(name string) (Command, bool) {
	cmd, ok := r.commands[name]
	return cmd, ok
}

// List returns all non-hidden registered commands sorted deterministically by group and name.
func (r *Registry) List() []Command {
	cmds := make([]Command, 0, len(r.commands))
	for _, cmd := range r.commands {
		if cmd.Hidden {
			continue
		}
		cmds = append(cmds, cmd)
	}
	sort.Slice(cmds, func(i, j int) bool {
		if cmds[i].Group != cmds[j].Group {
			return cmds[i].Group < cmds[j].Group
		}
		return cmds[i].Name < cmds[j].Name
	})
	return cmds
}

var defaultRegistry = NewRegistry()

// Register registers a command into the process-wide default registry during init().
func Register(cmd Command) {
	defaultRegistry.Register(cmd)
}
