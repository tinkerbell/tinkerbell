package conversion

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"text/template/parse"

	"gopkg.in/yaml.v3"
)

// maxIfAlternatives bounds the outputs of one if that are tried against the YAML.
const maxIfAlternatives = 64

// skeleton is a Template's data with its template constructs taken out: the YAML that is left, and
// what was taken out of it.
type skeleton struct {
	text strings.Builder
	// holes are the constructs that stand inside one string value, by the number of the placeholder
	// that replaces them in text: an action, or an if whose branches hold no line break.
	holes []parse.Node
	// regions are the branches of the other ifs. text holds what every branch renders, one after the
	// other, so that the YAML shows what each branch adds.
	regions []region
}

// region is the part of the skeleton's text that one branch of an if renders.
type region struct {
	start, end int
	// conditions are those of the branch and of the branches around it, outermost first.
	conditions []condition
}

// condition is an if's pipeline, already rewritten for v1alpha2, or its negation for the else branch.
type condition struct {
	pipe    *parse.PipeNode
	negated bool
}

// actionIndex names an action of a Template: its task, and its place in the task.
type actionIndex struct{ task, action int }

func (s *skeleton) add(list *parse.ListNode, conditions []condition) error {
	if list == nil {
		return nil
	}
	for _, n := range list.Nodes {
		switch n := n.(type) {
		case *parse.TextNode:
			s.text.Write(n.Text)
		case *parse.CommentNode:
		case *parse.ActionNode:
			s.hole(n)
		case *parse.IfNode:
			if staysOnOneLine(n) {
				s.hole(n)
				continue
			}
			if err := rewriteCondition(n.Pipe); err != nil {
				return err
			}
			for _, branch := range []struct {
				list    *parse.ListNode
				negated bool
			}{{n.List, false}, {n.ElseList, true}} {
				if branch.list == nil {
					continue
				}
				inner := append(slices.Clone(conditions), condition{pipe: n.Pipe, negated: branch.negated})
				start := s.text.Len()
				if err := s.add(branch.list, inner); err != nil {
					return err
				}
				s.regions = append(s.regions, region{start: start, end: s.text.Len(), conditions: inner})
			}
		default:
			return unsupported(n)
		}
	}
	return nil
}

func (s *skeleton) hole(n parse.Node) {
	s.text.WriteString(placeholder(len(s.holes)))
	s.holes = append(s.holes, n)
}

func placeholder(i int) string { return fmt.Sprintf("__tinkerbell_tpl_%d__", i) }

// staysOnOneLine reports whether nothing an if can render holds a line break, which a string value
// that the if is part of needs.
func staysOnOneLine(n *parse.IfNode) bool {
	for _, list := range []*parse.ListNode{n.List, n.ElseList} {
		if list == nil {
			continue
		}
		for _, c := range list.Nodes {
			switch c := c.(type) {
			case *parse.TextNode:
				if strings.ContainsAny(string(c.Text), "\r\n") {
					return false
				}
			case *parse.IfNode:
				if !staysOnOneLine(c) {
					return false
				}
			}
		}
	}
	return true
}

func decodeSkeleton(text string) (tplWorkflow, error) {
	var wf tplWorkflow
	dec := yaml.NewDecoder(strings.NewReader(text))
	dec.KnownFields(true)
	err := dec.Decode(&wf)
	return wf, err
}

// checkValueIfs makes sure that every if among the holes renders into the string value it stands in,
// whichever branch is taken. v1alpha1 parsed the YAML after the if was rendered, so a branch that
// renders a quote, a colon or a comment sign could change what the value is, or the YAML around it.
// Each output of the if is put in place of its placeholder: the YAML then has to be the YAML with the
// placeholder, with that output for the placeholder.
func (s *skeleton) checkValueIfs(wf tplWorkflow) error {
	text := s.text.String()
	for i, h := range s.holes {
		n, ok := h.(*parse.IfNode)
		if !ok {
			continue
		}
		outputs, err := alternatives(n)
		if err != nil {
			return err
		}
		for _, out := range outputs {
			got, err := decodeSkeleton(strings.Replace(text, placeholder(i), out, 1))
			if err != nil || !reflect.DeepEqual(got, replaceInWorkflow(wf, placeholder(i), out)) {
				return notConvertible("the output %q of %q changes the YAML it is in", out, "if "+n.Pipe.String())
			}
		}
	}
	return nil
}

// alternatives returns what an if can render, with a stand-in for each action inside it.
func alternatives(n *parse.IfNode) ([]string, error) {
	then, err := listAlternatives(n.List)
	if err != nil {
		return nil, err
	}
	otherwise, err := listAlternatives(n.ElseList)
	if err != nil {
		return nil, err
	}
	return append(then, otherwise...), nil
}

func listAlternatives(list *parse.ListNode) ([]string, error) {
	out := []string{""}
	if list == nil {
		return out, nil
	}
	appendAll := func(suffixes []string) error {
		if len(out)*len(suffixes) > maxIfAlternatives {
			return notConvertible("an if in a value has more than %d outputs", maxIfAlternatives)
		}
		next := make([]string, 0, len(out)*len(suffixes))
		for _, o := range out {
			for _, suffix := range suffixes {
				next = append(next, o+suffix)
			}
		}
		out = next
		return nil
	}
	for _, c := range list.Nodes {
		suffixes := []string{"x"}
		switch c := c.(type) {
		case *parse.TextNode:
			suffixes = []string{string(c.Text)}
		case *parse.CommentNode:
			continue
		case *parse.IfNode:
			nested, err := alternatives(c)
			if err != nil {
				return nil, err
			}
			suffixes = nested
		}
		if err := appendAll(suffixes); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// replaceInWorkflow returns wf with every occurrence of old in its string values replaced.
func replaceInWorkflow(wf tplWorkflow, old, replacement string) tplWorkflow {
	out := reflect.New(reflect.TypeFor[tplWorkflow]()).Elem()
	out.Set(replaceStrings(reflect.ValueOf(wf), old, replacement))
	return out.Interface().(tplWorkflow) //nolint:forcetypeassert // out is a tplWorkflow by construction.
}

func replaceStrings(v reflect.Value, old, replacement string) reflect.Value {
	switch v.Kind() {
	case reflect.String:
		return reflect.ValueOf(strings.ReplaceAll(v.String(), old, replacement)).Convert(v.Type())
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		for i := range v.NumField() {
			out.Field(i).Set(replaceStrings(v.Field(i), old, replacement))
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			out.Index(i).Set(replaceStrings(v.Index(i), old, replacement))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		for _, k := range v.MapKeys() {
			out.SetMapIndex(replaceStrings(k, old, replacement), replaceStrings(v.MapIndex(k), old, replacement))
		}
		return out
	default:
		return v
	}
}

// actionConditions returns, for the actions that an if is around, the conditions under which the
// Template has them. The only thing a branch of such an if may hold is whole actions: v1alpha2 can
// leave an action out (its if field), and nothing else.
func (s *skeleton) actionConditions() (map[actionIndex][]condition, error) {
	if len(s.regions) == 0 {
		return nil, nil
	}
	errNotActions := notConvertible(`it uses "if" around something other than whole actions`)
	text := s.text.String()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil || len(doc.Content) != 1 {
		return nil, notConvertible("its YAML depends on template output: %v", err)
	}
	nodes := subtree(doc.Content[0])
	for _, n := range nodes {
		// An alias stands where it is used, with the lines of what it is an alias of.
		if n.Kind == yaml.AliasNode || n.Anchor != "" {
			return nil, notConvertible(`it uses "if" in YAML that has anchors`)
		}
	}
	type item struct {
		index actionIndex
		node  *yaml.Node
	}
	var items []item
	// lists are the lists of actions. A list begins where its first entry does, so a branch that holds
	// the first action of a task holds the beginning of the list too, and not the list.
	var lists []*yaml.Node
	if tasks := mappingValue(doc.Content[0], "tasks"); tasks != nil && tasks.Kind == yaml.SequenceNode {
		for t, task := range tasks.Content {
			actions := mappingValue(task, "actions")
			if actions == nil || actions.Kind != yaml.SequenceNode {
				continue
			}
			lists = append(lists, actions)
			for a, action := range actions.Content {
				items = append(items, item{index: actionIndex{t, a}, node: action})
			}
		}
	}

	lines := strings.SplitAfter(text, "\n")
	lineStarts := make([]int, len(lines))
	for i, offset := 0, 0; i < len(lines); i++ {
		lineStarts[i] = offset
		offset += len(lines[i])
	}
	// lineOf returns the line of an offset, counted from 1 as a yaml.Node's is.
	lineOf := func(offset int) int {
		i, found := slices.BinarySearch(lineStarts, offset)
		if !found {
			i--
		}
		return i + 1
	}
	startsNode := func(line int) bool {
		return slices.ContainsFunc(nodes, func(n *yaml.Node) bool { return n.Line == line })
	}

	out := map[actionIndex][]condition{}
	for _, r := range s.regions {
		content := text[r.start:r.end]
		trimmed := strings.TrimSpace(content)
		if trimmed == "" {
			continue
		}
		start := r.start + strings.Index(content, trimmed)
		end := start + len(trimmed)
		first, last := lineOf(start), lineOf(end-1)
		// The branch has to begin where an entry of a list begins and to end where a line ends.
		before := text[lineStarts[first-1]:start]
		after, _, _ := strings.Cut(text[end:], "\n")
		if strings.TrimSpace(before) != "" || strings.TrimSpace(after) != "" || text[start] != '-' {
			return nil, errNotActions
		}
		inBranch := func(n *yaml.Node) bool { return n.Line >= first && n.Line <= last }
		covered := 0
		for _, it := range items {
			if !inBranch(it.node) {
				continue
			}
			whole := subtree(it.node)
			if !allOf(whole, inBranch) {
				return nil, errNotActions
			}
			covered += len(whole)
			// The branches of an if inside another hold fewer lines and more conditions.
			if len(r.conditions) > len(out[it.index]) {
				out[it.index] = r.conditions
			}
		}
		if covered == 0 || covered != countOf(nodes, func(n *yaml.Node) bool { return inBranch(n) && !slices.Contains(lists, n) }) {
			return nil, errNotActions
		}
		// What follows the branch has to begin something new: a value of the last action that goes on
		// after the branch would be cut in two by the if.
		for line := last + 1; line <= len(lines); line++ {
			rest := strings.TrimSpace(lines[line-1])
			if rest == "" || strings.HasPrefix(rest, "#") {
				continue
			}
			if !startsNode(line) {
				return nil, errNotActions
			}
			break
		}
	}
	return out, nil
}

// subtree returns a YAML node and everything in it.
func subtree(n *yaml.Node) []*yaml.Node {
	out := []*yaml.Node{n}
	for _, c := range n.Content {
		out = append(out, subtree(c)...)
	}
	return out
}

func mappingValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func allOf(nodes []*yaml.Node, f func(*yaml.Node) bool) bool {
	return countOf(nodes, f) == len(nodes)
}

func countOf(nodes []*yaml.Node, f func(*yaml.Node) bool) int {
	n := 0
	for _, node := range nodes {
		if f(node) {
			n++
		}
	}
	return n
}

// ifField returns the if field of an action that the Template has under the conditions: a template
// that renders "true" when the v1alpha1 engine would have rendered the action, and "false" otherwise.
func ifField(conditions []condition) string {
	if len(conditions) == 0 {
		return ""
	}
	if len(conditions) == 1 {
		yes, no := "true", "false"
		if conditions[0].negated {
			yes, no = no, yes
		}
		return fmt.Sprintf("{{if %s}}%s{{else}}%s{{end}}", conditions[0].pipe, yes, no)
	}
	// and stops at the first condition that does not hold, as the nested ifs of the Template did.
	terms := make([]string, len(conditions))
	for i, c := range conditions {
		terms[i] = fmt.Sprintf("(%s)", c.pipe)
		if c.negated {
			terms[i] = fmt.Sprintf("(not %s)", terms[i])
		}
	}
	return fmt.Sprintf("{{if and %s}}true{{else}}false{{end}}", strings.Join(terms, " "))
}
