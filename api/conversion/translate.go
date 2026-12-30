package conversion

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var invalidNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// TemplateTaskNames returns the names of the Tasks a converted Template's tasks
// become: "<template>-<task>", made a valid object name and unique.
func TemplateTaskNames(template string, c *TemplateConversion) []string {
	names := make([]string, len(c.Tasks))
	seen := map[string]bool{}
	for i, t := range c.Tasks {
		suffix := strings.Trim(invalidNameChars.ReplaceAllString(strings.ToLower(t.Name), "-"), "-")
		if suffix == "" {
			suffix = strconv.Itoa(i)
		}
		name := template + "-" + suffix
		if len(name) > 253 {
			name = strings.TrimRight(name[:253], "-")
		}
		for n := 2; seen[name]; n++ {
			name = fmt.Sprintf("%s-%s-%d", template, suffix, n)
		}
		seen[name] = true
		names[i] = name
	}
	return names
}

// AnnotationTranslation is set on an object of a kind only v1alpha1 has (a
// Template, a WorkflowRuleSet, a bmc Machine, a bmc Task) that no v1alpha2
// object replaced, to the reason why. It is removed once one does. An object
// that has the annotation is one that was not replaced, and so was not deleted.
const AnnotationTranslation = "tinkerbell.org/v1alpha2-translation"

// AnnotationTemplateTask is set on Tasks translated from a v1alpha1 Template to
// what the Template says about the task besides its actions, as the JSON of a
// TemplateTaskInfo. With it the Tasks of a Template hold everything the
// Template did, so that they replace it: a Workflow or WorkflowRuleSet that
// names the Template runs its Tasks once the Template is gone (see
// TemplateFromTasks).
const AnnotationTemplateTask = "tinkerbell.org/v1alpha1-template-task"

// TemplateTaskInfo is what a v1alpha1 Template says about one of its tasks that
// a v1alpha2 Task has no field for.
type TemplateTaskInfo struct {
	// Name is the template task's name, which a Workflow reports the task under.
	Name string `json:"name"`
	// Index is the place of the task among the Template's tasks, from 0, and Of how many there are.
	Index int `json:"index"`
	Of    int `json:"of"`
	// WorkerKey is the hardwareMap key the task's worker comes from, or Worker the literal worker.
	WorkerKey string `json:"workerKey,omitempty"`
	Worker    string `json:"worker,omitempty"`
	// GlobalTimeout is the Template's global_timeout, in seconds.
	GlobalTimeout int64 `json:"globalTimeout,omitempty"`
}

// AnnotationWorkflowRuleSet is set on a Policy translated from a v1alpha1
// WorkflowRuleSet to the name of the rule set, which is in the Policy's
// namespace. While it is there the Policy follows the rule set and enrolls in
// its place. Nothing else ties the two: a Policy has no owner, so it stays when
// the rule set is deleted.
const AnnotationWorkflowRuleSet = "tinkerbell.org/v1alpha1-workflowruleset"

// legacyOwnerAPIVersion is the API version of the owner references that
// translations had before they were tied to what they follow by an annotation.
const legacyOwnerAPIVersion = "tinkerbell.org/v1alpha1"

const (
	kindTemplate        = "Template"
	kindWorkflowRuleSet = "WorkflowRuleSet"
)

// TaskTemplate returns the name of the v1alpha1 Template that task follows, in
// its namespace: the Template it was translated from and is kept equal to, as
// the AnnotationTemplate annotation says. It is "" for a Task that follows
// none, which is a Task somebody wrote, or took over by removing the annotation.
func TaskTemplate(task *v1alpha2.Task) string {
	return task.Annotations[AnnotationTemplate]
}

// PolicyRuleSet returns the name of the v1alpha1 WorkflowRuleSet that policy
// follows, in its namespace, as the AnnotationWorkflowRuleSet annotation says,
// or "" for a Policy that follows none. A Policy translated before the
// annotation existed says it with an owner reference.
func PolicyRuleSet(policy *v1alpha2.Policy) string {
	if name := policy.Annotations[AnnotationWorkflowRuleSet]; name != "" {
		return name
	}
	if ref := metav1.GetControllerOf(policy); ref != nil && ref.APIVersion == legacyOwnerAPIVersion && ref.Kind == kindWorkflowRuleSet {
		return ref.Name
	}
	return ""
}

// DropTemplateOwner removes from task the owner references to v1alpha1
// Templates, which translated Tasks had before they followed their Template by
// annotation. It reports whether there was one: with it, deleting the Template
// deletes the Task.
func DropTemplateOwner(task *v1alpha2.Task) bool {
	return dropLegacyOwners(&task.ObjectMeta, kindTemplate)
}

// DropWorkflowRuleSetOwner removes from policy the owner references to v1alpha1
// WorkflowRuleSets, as DropTemplateOwner does for a Task.
func DropWorkflowRuleSetOwner(policy *v1alpha2.Policy) bool {
	return dropLegacyOwners(&policy.ObjectMeta, kindWorkflowRuleSet)
}

func dropLegacyOwners(meta *metav1.ObjectMeta, kind string) bool {
	kept := slices.DeleteFunc(slices.Clone(meta.OwnerReferences), func(ref metav1.OwnerReference) bool {
		return ref.APIVersion == legacyOwnerAPIVersion && ref.Kind == kind
	})
	if len(kept) == len(meta.OwnerReferences) {
		return false
	}
	if len(kept) == 0 {
		kept = nil
	}
	meta.OwnerReferences = kept
	return true
}

// TemplateTasks returns the v1alpha2 Tasks for a converted Template, in the
// Template's namespace.
func TemplateTasks(tpl *v1alpha1.Template, c *TemplateConversion) []v1alpha2.Task {
	names := TemplateTaskNames(tpl.Name, c)
	out := make([]v1alpha2.Task, len(c.Tasks))
	for i, t := range c.Tasks {
		// Encoding a struct of strings and numbers does not fail.
		info, _ := json.Marshal(TemplateTaskInfo{
			Name: t.Name, Index: i, Of: len(c.Tasks),
			WorkerKey: t.WorkerKey, Worker: t.Worker, GlobalTimeout: c.GlobalTimeout,
		})
		out[i] = v1alpha2.Task{
			TypeMeta: metav1.TypeMeta{APIVersion: v1alpha2.GroupVersion.String(), Kind: "Task"},
			ObjectMeta: metav1.ObjectMeta{
				Name: names[i], Namespace: tpl.Namespace,
				Annotations: map[string]string{AnnotationTemplate: tpl.Name, AnnotationTemplateTask: string(info)},
			},
			Spec: *t.Spec.DeepCopy(),
		}
	}
	return out
}

// TemplateFromTasks returns the conversion of the v1alpha1 Template named
// template as the Tasks that follow it hold it, and the names of those Tasks, in
// the order of the Template's tasks. It is what is left of a Template that was
// replaced by its Tasks. tasks are the Tasks of the Template's namespace.
//
// It returns nil when no Task follows the Template, and a NotConvertibleError
// when the Tasks that do are not all of the Template's: one was deleted, or
// taken over by removing its annotation.
func TemplateFromTasks(template string, tasks []v1alpha2.Task) (*TemplateConversion, []string, error) {
	type entry struct {
		info TemplateTaskInfo
		task *v1alpha2.Task
	}
	if template == "" {
		// A Task that follows no Template names none: it does not follow the one without a name.
		return nil, nil, nil
	}
	var entries []entry
	for i := range tasks {
		task := &tasks[i]
		if TaskTemplate(task) != template {
			continue
		}
		var info TemplateTaskInfo
		if err := json.Unmarshal([]byte(task.Annotations[AnnotationTemplateTask]), &info); err != nil {
			return nil, nil, notConvertible("task %q follows template %q but its %s annotation does not say which of its tasks it is: %v", task.Name, template, AnnotationTemplateTask, err)
		}
		entries = append(entries, entry{info: info, task: task})
	}
	if len(entries) == 0 {
		return nil, nil, nil
	}
	slices.SortFunc(entries, func(a, b entry) int { return a.info.Index - b.info.Index })
	conv := &TemplateConversion{GlobalTimeout: entries[0].info.GlobalTimeout}
	names := make([]string, 0, len(entries))
	for i, e := range entries {
		if e.info.Index != i || e.info.Of != len(entries) {
			return nil, nil, notConvertible("template %q was replaced by %d Tasks, of which %d are left", template, entries[0].info.Of, len(entries))
		}
		conv.Tasks = append(conv.Tasks, TemplateTask{Name: e.info.Name, WorkerKey: e.info.WorkerKey, Worker: e.info.Worker, Spec: *e.task.Spec.DeepCopy()})
		names = append(names, e.task.Name)
	}
	return conv, names, nil
}

// workflowTaskNames returns the names the tasks of a converted Template take in a Workflow or Policy:
// the template task's name as a DNS label of at most 63 characters, unique.
func workflowTaskNames(c *TemplateConversion) []string {
	names := make([]string, len(c.Tasks))
	seen := map[string]bool{}
	for i, t := range c.Tasks {
		base := strings.Trim(invalidNameChars.ReplaceAllString(strings.ToLower(t.Name), "-"), "-")
		if len(base) > 63 {
			base = strings.TrimRight(base[:63], "-")
		}
		if base == "" {
			base = "task-" + strconv.Itoa(i)
		}
		name := base
		for n := 2; seen[name]; n++ {
			suffix := "-" + strconv.Itoa(n)
			name = strings.TrimRight(base[:min(len(base), 63-len(suffix))], "-") + suffix
		}
		seen[name] = true
		names[i] = name
	}
	return names
}

// WorkflowRuleSetToPolicy translates a WorkflowRuleSet to a Policy, given the
// conversion of the Template it uses. The Policy creates the same Workflows,
// running the Template's Tasks on the enrolling Agent. That requires every
// task's worker to be the rule set's agentValue, which is the Agent; anything
// else returns a NotConvertibleError.
//
// A rule set matches when any of its rules (patterns) does, and a Policy rule has one pattern, so
// each pattern becomes a rule named "<ruleset>-<i>" with priority 0, as a rule set has none.
// The patterns are written against the legacy agent attributes and the Policy matches the new shape,
// so their paths are rewritten (see rewriteAttributesPattern).
func WorkflowRuleSetToPolicy(rs *v1alpha1.WorkflowRuleSet, c *TemplateConversion) (*v1alpha2.Policy, error) {
	wf := rs.Spec.Workflow
	if len(c.Tasks) > 32 {
		return nil, notConvertible("template %s has %d tasks; a Policy creates at most 32", wf.Template.Ref, len(c.Tasks))
	}
	config := v1alpha2.WorkflowConfig{
		AddAttributes: wf.AddAttributes,
		Disabled:      convert.CopyPtr(wf.Disabled),
	}
	if len(wf.Template.KVs) > 0 {
		config.Vars = copyMap(wf.Template.KVs)
	}
	if c.GlobalTimeout > 0 {
		config.TimeoutSeconds = convert.Ptr(c.GlobalTimeout)
	}
	taskNames := TemplateTaskNames(wf.Template.Ref, c)
	names := workflowTaskNames(c)
	for i, t := range c.Tasks {
		if t.WorkerKey == "" || t.WorkerKey != wf.Template.AgentValue {
			return nil, notConvertible("task %q runs on %q, not on the enrolling Agent (%q)", t.Name, convert.OrDefault(t.WorkerKey, t.Worker), wf.Template.AgentValue)
		}
		config.Tasks = append(config.Tasks, v1alpha2.WorkflowTaskConfig{
			Name:    names[i],
			TaskRef: v1alpha2.SimpleReference{Name: taskNames[i]},
		})
	}

	var rules []v1alpha2.WorkflowRule
	for i, r := range rs.Spec.Rules {
		pattern, err := rewriteAttributesPattern(r)
		if err != nil {
			return nil, err
		}
		rules = append(rules, v1alpha2.WorkflowRule{
			Name:              fmt.Sprintf("%s-%d", rs.Name, i),
			AttributesPattern: v1alpha2.AttributesPattern{Raw: pattern},
			Config:            *config.DeepCopy(),
		})
	}
	return &v1alpha2.Policy{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha2.GroupVersion.String(), Kind: "Policy"},
		ObjectMeta: metav1.ObjectMeta{Name: rs.Name, Namespace: rs.Namespace, Annotations: map[string]string{AnnotationWorkflowRuleSet: rs.Name}},
		Spec:       v1alpha2.PolicySpec{WorkflowAutoCreation: &v1alpha2.WorkflowAutoCreationRules{Rules: rules}},
	}, nil
}

// legacyAttributePaths maps the paths of the legacy agent attribute patterns, which WorkflowRuleSets
// are written against, to their paths in the v1alpha2 Attributes, which Policies match. A pattern is a
// nested object whose leaves are arrays of values; a leaf's path is not in the table when the legacy
// type has no such field.
var legacyAttributePaths = func() map[string]string {
	m := map[string]string{}
	same := func(prefix string, leaves ...string) {
		for _, l := range leaves {
			m[prefix+"."+l] = prefix + "." + l
		}
	}
	rename := func(from, to string) { m[from] = to }
	same("cpu", "totalCores", "totalThreads")
	for _, l := range []string{"cores", "threads", "vendor", "model", "capabilities"} {
		rename("cpu.processors."+l, "cpu.sockets."+l)
	}
	rename("cpu.processors.id", "cpu.sockets.slot")
	same("memory", "totalBytes", "usableBytes")
	same("blockDevices", "name", "controllerType", "driveType", "sizeBytes", "physicalBlockSizeBytes", "vendor", "model", "wwn", "serialNumber", "path")
	same("networkInterfaces", "name")
	for _, l := range []string{"mac", "speedMbps", "enabledCapabilities"} {
		rename("networkInterfaces."+l, "networkInterfaces.ports."+l)
	}
	for _, l := range []string{"chassisID", "systemName", "portID", "portDescription"} {
		rename("networkInterfaces.lldpNeighbors."+l, "networkInterfaces.ports.lldpNeighbors."+l)
	}
	for _, kind := range []string{"pciDevices", "gpuDevices"} {
		same(kind, "vendor", "class", "driver")
		rename(kind+".product", kind+".model")
	}
	rename("chassis.serial", "chassis.serialNumber")
	same("chassis", "vendor")
	same("bios", "vendor", "releaseDate")
	rename("bios.version", "bios.firmwareVersion")
	same("baseboard", "vendor", "serialNumber")
	rename("baseboard.product", "baseboard.model")
	rename("baseboard.version", "baseboard.firmwareVersion")
	same("product", "name", "vendor", "serialNumber")
	return m
}()

// rewriteAttributesPattern rewrites a WorkflowRuleSet rule, a Quamina pattern over the legacy agent
// attributes, to the same pattern over the v1alpha2 Attributes, the shape a Policy matches. A path the
// legacy attributes do not have returns a NotConvertibleError.
func rewriteAttributesPattern(rule string) (json.RawMessage, error) {
	dec := json.NewDecoder(strings.NewReader(rule))
	dec.UseNumber()
	var in map[string]any
	if err := dec.Decode(&in); err != nil {
		return nil, notConvertible("rule %s is not a JSON object: %v", rule, err)
	}
	out := map[string]any{}
	if err := rewritePatternNode(rule, "", in, out); err != nil {
		return nil, err
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("encoding the Policy pattern: %w", err)
	}
	return b, nil
}

func rewritePatternNode(rule, path string, in, out map[string]any) error {
	for _, k := range slices.Sorted(maps.Keys(in)) {
		p := k
		if path != "" {
			p = path + "." + k
		}
		switch v := in[k].(type) {
		case map[string]any:
			if err := rewritePatternNode(rule, p, v, out); err != nil {
				return err
			}
		case []any:
			to, ok := legacyAttributePaths[p]
			if !ok {
				return notConvertible("rule %s is not an Agent attribute pattern v1alpha2 can express: unknown attribute %q", rule, p)
			}
			if to == "cpu.sockets.slot" {
				// The legacy processor id is a number; a socket's slot is a string, and Quamina does not
				// match a number with a string.
				var err error
				if v, err = slotValues(rule, v); err != nil {
					return err
				}
			}
			setPath(out, strings.Split(to, "."), v)
		default:
			return notConvertible("rule %s is not an Agent attribute pattern v1alpha2 can express: %q is not a list of values", rule, p)
		}
	}
	return nil
}

func slotValues(rule string, in []any) ([]any, error) {
	out := make([]any, len(in))
	for i, v := range in {
		switch v := v.(type) {
		case json.Number:
			out[i] = v.String()
		case string:
			out[i] = v
		default:
			return nil, notConvertible("rule %s matches a processor id with %v, which has no socket slot form", rule, v)
		}
	}
	return out, nil
}

func setPath(m map[string]any, path []string, v any) {
	for _, k := range path[:len(path)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[path[len(path)-1]] = v
}

func copyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	return maps.Clone(in)
}
