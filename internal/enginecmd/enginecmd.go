// Package enginecmd reads the templates in an engine's command and
// environment.
package enginecmd

import (
	"errors"
	"text/template"
	"text/template/parse"
)

// Socket is the template field for the path of the engine's Unix socket, in
// a directory only the job's user can enter.
const Socket = "Socket"

// ErrPort is returned for a command that uses {{.Port}}, which was removed.
var ErrPort = errors.New("uses {{.Port}}, which was removed; listen on {{.Socket}} instead (llama-server --host {{.Socket}}, vllm serve --uds {{.Socket}})")

// Check reports an engine command or environment that uses {{.Port}}.
func Check(command []string, env map[string]string) error {
	words := append([]string(nil), command...)
	for _, v := range env {
		words = append(words, v)
	}
	uses, err := Uses(words...)
	if err != nil {
		return err
	}
	if uses["Port"] {
		return ErrPort
	}
	return nil
}

// Uses reports which fields of the data the templates in words refer to, such
// as Socket for {{.Socket}} or {{$.Socket}}.
func Uses(words ...string) (map[string]bool, error) {
	uses := map[string]bool{}
	for _, w := range words {
		t, err := template.New("").Parse(w)
		if err != nil {
			return nil, err
		}
		for _, d := range t.Templates() {
			if d.Tree != nil {
				walk(d.Root, func(name string) { uses[name] = true })
			}
		}
	}
	return uses, nil
}

// walk calls f with the first name of each field in the tree.
func walk(n parse.Node, f func(string)) {
	switch n := n.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, c := range n.Nodes {
				walk(c, f)
			}
		}
	case *parse.ActionNode:
		walk(n.Pipe, f)
	case *parse.PipeNode:
		if n != nil {
			for _, c := range n.Cmds {
				walk(c, f)
			}
		}
	case *parse.CommandNode:
		for _, a := range n.Args {
			walk(a, f)
		}
	case *parse.ChainNode:
		walk(n.Node, f)
	case *parse.FieldNode:
		f(n.Ident[0])
	case *parse.VariableNode:
		if len(n.Ident) > 1 && n.Ident[0] == "$" {
			f(n.Ident[1])
		}
	case *parse.IfNode:
		walkBranch(&n.BranchNode, f)
	case *parse.RangeNode:
		walkBranch(&n.BranchNode, f)
	case *parse.WithNode:
		walkBranch(&n.BranchNode, f)
	case *parse.TemplateNode:
		walk(n.Pipe, f)
	}
}

func walkBranch(b *parse.BranchNode, f func(string)) {
	walk(b.Pipe, f)
	walk(b.List, f)
	walk(b.ElseList, f)
}
