// Package removaltest reads removal.txt, the table of what the removal of the
// OpenShift AI option does with each object, for the tests of the operator and
// of the scripts.
package removaltest

import (
	_ "embed"
	"fmt"
	"strings"
)

//go:embed removal.txt
var table string

// State is whose an object is, and what it names.
type State struct {
	Ours    bool
	Targets []string // "here", "else", "?" or "?service", one for each webhook or subject
	Bound   string   // the name of the role or policy that it binds; "" is its own name
}

// Answer is what the removal does.
type Answer struct {
	Holds   []int // the objects of the case, by index, for which nothing goes while the namespace is there
	Stays   []int // the others that stay when the rest goes
	Another bool  // for the script, another install's: nothing goes, and it does not stop
}

// Case is one object, or two, that are not as the option was installed.
type Case struct {
	Name    string
	Objects []string // "Kind/name" of a pair; "Kind" of a single, for each object of the kind
	States  []State
	Want    Answer
}

// Cases returns the cases of the table.
func Cases() ([]Case, error) {
	var out []Case
	var head, columns []string
	for i, line := range strings.Split(strings.ReplaceAll(table, "\r\n", "\n"), "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 0 || f[0] == "#":
		case f[0] == "single" || f[0] == "pair":
			head, columns = f, nil
		case head == nil:
			return nil, fmt.Errorf("line %d: before the first section", i+1)
		case head[0] == "single":
			if len(f) != 2 {
				return nil, fmt.Errorf("line %d: want a state and an answer", i+1)
			}
			for _, kind := range head[1:] {
				c, err := newCase([]string{kind}, f[:1], f[1])
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", i+1, err)
				}
				out = append(out, c)
			}
		case columns == nil:
			columns = f
		case len(f) != len(columns)+1 || len(head) != 3:
			return nil, fmt.Errorf("line %d: %d answers for %d columns", i+1, len(f)-1, len(columns))
		default:
			for j, column := range columns {
				c, err := newCase(head[1:], []string{f[0], column}, f[j+1])
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", i+1, err)
				}
				out = append(out, c)
			}
		}
	}
	return out, nil
}

func newCase(objects, states []string, answer string) (Case, error) {
	c := Case{Objects: objects}
	var names []string
	for i, text := range states {
		names = append(names, objects[i]+" "+text)
		text, bound, _ := strings.Cut(text, ">")
		who, targets, _ := strings.Cut(text, ":")
		if who != "ours" && who != "theirs" {
			return c, fmt.Errorf("state %q", text)
		}
		s := State{Ours: who == "ours", Bound: bound}
		if targets != "" {
			s.Targets = strings.Split(targets, "+")
		}
		for _, t := range s.Targets {
			if t != "here" && t != "else" && t != "?" && t != "?service" {
				return c, fmt.Errorf("target %q", t)
			}
		}
		c.States = append(c.States, s)
	}
	c.Name = strings.Join(names, ", ")
	if answer == "0" {
		return c, nil
	}
	holds, stays := "", answer
	if hold, ok := strings.CutPrefix(answer, "!"); ok {
		hold, c.Want.Another = strings.CutSuffix(hold, "*")
		holds, stays, _ = strings.Cut(hold, "+")
		if holds == "" {
			return c, fmt.Errorf("answer %q names nothing that holds", answer)
		}
	}
	for _, list := range []struct {
		text string
		to   *[]int
	}{{holds, &c.Want.Holds}, {stays, &c.Want.Stays}} {
		for _, n := range list.text {
			i := int(n - '1')
			if i < 0 || i >= len(states) {
				return c, fmt.Errorf("answer %q", answer)
			}
			*list.to = append(*list.to, i)
		}
	}
	return c, nil
}
