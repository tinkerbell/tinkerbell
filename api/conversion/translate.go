package conversion

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"

	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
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

// AnnotationTemplateTask is set on Tasks translated from a v1alpha1 Template to
// the name of the template task they came from. The Workflow engine uses it as
// the rendered task's name, so Workflows rewritten onto these Tasks report the
// same task names as before.
const AnnotationTemplateTask = "tinkerbell.org/v1alpha1-template-task"

// TemplateTasks returns the v1alpha2 Tasks for a converted Template, in the
// Template's namespace.
func TemplateTasks(tpl *v1alpha1.Template, c *TemplateConversion) []v1alpha2.Task {
	names := TemplateTaskNames(tpl.Name, c)
	out := make([]v1alpha2.Task, len(c.Tasks))
	for i, t := range c.Tasks {
		out[i] = v1alpha2.Task{
			TypeMeta: metav1.TypeMeta{APIVersion: v1alpha2.GroupVersion.String(), Kind: "Task"},
			ObjectMeta: metav1.ObjectMeta{
				Name: names[i], Namespace: tpl.Namespace,
				Annotations: map[string]string{AnnotationTemplate: tpl.Name, AnnotationTemplateTask: t.Name},
			},
			Spec: *t.Spec.DeepCopy(),
		}
	}
	return out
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
		ObjectMeta: metav1.ObjectMeta{Name: rs.Name, Namespace: rs.Namespace},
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

// MachineConnectionToV1Alpha2 converts the connection of a deprecated bmc
// Machine, which is in namespace, to the v1alpha2 form used in Hardware.spec.bmc and Jobs.
//
// v1alpha2 differs in more than names. The Secret references (credentials, and the RPC provider's HMAC
// secrets) are in the namespace of the object that holds the connection, so only their names are kept,
// and a Secret in another namespace returns a NotConvertibleError instead of being pointed at a Secret
// of the same name here. insecureTLS true is tls.verificationDisabled true, and false is no tls. The
// provider order is providerSelection with policy Prefer, and providerOptions.providers with policy
// Only. The top-level port is dropped, and never becomes a provider's port: Rufio and SecondStar never
// read it (only providerOptions.*.port), so moving it into a provider would change which port is dialled
// (a Redfish-only Machine with the defaulted 623 would be dialled on 623). The bmc Machine keeps it.
// A provider name v1alpha2 does not know, or a value it cannot hold, returns a NotConvertibleError.
func MachineConnectionToV1Alpha2(c bmcv1.Connection, namespace string) (*bmcv2.Connection, error) {
	out := &bmcv2.Connection{Host: c.Host}
	if c.InsecureTLS {
		out.TLS = &bmcv2.TLS{VerificationDisabled: convert.Ptr(true)}
	}
	if name := c.AuthSecretRef.Name; name != "" {
		if err := sameNamespace("credentials Secret", c.AuthSecretRef.Namespace, name, namespace); err != nil {
			return nil, err
		}
		out.CredentialsSecretRef = &bmcv2.CredentialsSecretReference{Name: name}
	}
	po, err := providerOptionsToV2(c.ProviderOptions, namespace)
	if err != nil {
		return nil, err
	}
	out.ProviderOptions = po
	if out.ProviderSelection, err = providerSelectionToV2(c.ProviderOptions); err != nil {
		return nil, err
	}
	// c.Port, the top-level port, is dropped: see MachineConnectionToV1Alpha2.
	return out, nil
}

func sameNamespace(what, ns, name, want string) error {
	if ns != "" && ns != want {
		return notConvertible("%s %s/%s is not in the namespace of the object that holds the connection (%s)", what, ns, name, want)
	}
	return nil
}

// providerNames are the v1alpha1 provider names, lower case, as v1alpha2 spells them. bmclib registers
// two IPMI providers, and v1alpha1's "ipmi" names both.
var providerNames = map[string][]bmcv2.ProviderName{
	"ipmi":          {bmcv2.ProviderNameIPMITool, bmcv2.ProviderNameIPMI},
	"ipmitool":      {bmcv2.ProviderNameIPMITool},
	"asrockrack":    {bmcv2.ProviderNameASRockRack},
	"gofish":        {bmcv2.ProviderNameRedfish},
	"redfish":       {bmcv2.ProviderNameRedfish},
	"intelamt":      {bmcv2.ProviderNameIntelAMT},
	"dell":          {bmcv2.ProviderNameDell},
	"lenovo":        {bmcv2.ProviderNameLenovo},
	"compal":        {bmcv2.ProviderNameCompal},
	"supermicro":    {bmcv2.ProviderNameSupermicro},
	"openbmc":       {bmcv2.ProviderNameOpenBMC},
	"homeassistant": {bmcv2.ProviderNameHomeAssistant},
	"rpc":           {bmcv2.ProviderNameRPC},
}

func expandProviders(in []bmcv1.ProviderName) ([]bmcv2.ProviderName, error) {
	var out []bmcv2.ProviderName
	for _, n := range in {
		names, ok := providerNames[strings.ToLower(string(n))]
		if !ok {
			return nil, notConvertible("provider %q has no v1alpha2 name", n)
		}
		for _, name := range names {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out, nil
}

func providerSelectionToV2(po *bmcv1.ProviderOptions) (*bmcv2.ProviderSelection, error) {
	if po == nil {
		return nil, nil
	}
	preferred, err := expandProviders(po.PreferredOrder)
	if err != nil {
		return nil, err
	}
	only, err := expandProviders(po.Providers)
	if err != nil {
		return nil, err
	}
	switch {
	case len(only) > 0:
		// Only the listed providers are used, the preferred ones first.
		var ordered []bmcv2.ProviderName
		for _, p := range preferred {
			if slices.Contains(only, p) {
				ordered = append(ordered, p)
			}
		}
		for _, p := range only {
			if !slices.Contains(ordered, p) {
				ordered = append(ordered, p)
			}
		}
		return &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyOnly, Providers: ordered}, nil
	case len(preferred) > 0:
		return &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: preferred}, nil
	}
	return nil, nil
}

func toPort(p int, what string) (int32, error) {
	if p < 0 || p > 65535 {
		return 0, notConvertible("%s port %d is not a port number", what, p)
	}
	return int32(p), nil
}

func providerOptionsToV2(in *bmcv1.ProviderOptions, namespace string) (*bmcv2.ProviderOptions, error) {
	if in == nil {
		return nil, nil
	}
	out := &bmcv2.ProviderOptions{}
	var err error
	if r := in.Redfish; r != nil {
		o := &bmcv2.RedfishOptions{SystemName: r.SystemName}
		if o.Port, err = toPort(r.Port, "redfish"); err != nil {
			return nil, err
		}
		if r.UseBasicAuth {
			o.UseBasicAuth = convert.Ptr(true)
		}
		if r.DisableEtagMatch {
			o.EtagMatchDisabled = convert.Ptr(true)
		}
		out.Redfish = o
	}
	if i := in.IPMITOOL; i != nil {
		o := &bmcv2.IPMITOOLOptions{CipherSuite: i.CipherSuite}
		if o.Port, err = toPort(i.Port, "ipmi"); err != nil {
			return nil, err
		}
		out.IPMITool = o
	}
	if a := in.IntelAMT; a != nil {
		o := &bmcv2.IntelAMTOptions{HostScheme: a.HostScheme}
		if o.Port, err = toPort(a.Port, "intelAMT"); err != nil {
			return nil, err
		}
		out.IntelAMT = o
	}
	if h := in.HomeAssistant; h != nil {
		if h.PowerOperationDelaySeconds > math.MaxInt32 {
			return nil, notConvertible("homeassistant powerOperationDelaySeconds %d is too large", h.PowerOperationDelaySeconds)
		}
		out.HomeAssistant = &bmcv2.HomeAssistantOptions{SwitchEntityID: h.SwitchEntityID, PowerOperationDelaySeconds: int32(h.PowerOperationDelaySeconds)}
	}
	if r := in.RPC; r != nil {
		o, err := rpcOptionsToV2(r, namespace)
		if err != nil {
			return nil, err
		}
		out.RPC = o
	}
	if reflect.DeepEqual(out, &bmcv2.ProviderOptions{}) {
		return nil, nil
	}
	return out, nil
}

func rpcOptionsToV2(r *bmcv1.RPCOptions, namespace string) (*bmcv2.RPCOptions, error) {
	o := &bmcv2.RPCOptions{ConsumerURL: r.ConsumerURL}
	if r.LogNotificationsDisabled {
		o.LogNotificationsDisabled = convert.Ptr(true)
	}
	// The request and experimental options have the same JSON form in both versions.
	if r.Request != nil {
		o.Request = &bmcv2.RequestOpts{}
		if err := convert.JSONCopy(r.Request, o.Request); err != nil {
			return nil, fmt.Errorf("converting BMC RPC request options: %w", err)
		}
	}
	if r.Experimental != nil {
		o.Experimental = &bmcv2.ExperimentalOpts{}
		if err := convert.JSONCopy(r.Experimental, o.Experimental); err != nil {
			return nil, fmt.Errorf("converting BMC RPC experimental options: %w", err)
		}
	}
	if s := r.Signature; s != nil {
		o.Signature = &bmcv2.SignatureOpts{HeaderName: s.HeaderName, IncludedPayloadHeaders: slices.Clone(s.IncludedPayloadHeaders)}
		if s.AppendAlgoToHeaderDisabled {
			o.Signature.AppendAlgorithmToHeaderDisabled = convert.Ptr(true)
		}
	}
	if h := r.HMAC; h != nil {
		o.HMAC = &bmcv2.HMACOpts{}
		if h.PrefixSigDisabled {
			o.HMAC.AlgorithmPrefixDisabled = convert.Ptr(true)
		}
		for alg, refs := range h.Secrets {
			if o.HMAC.SecretRefs == nil {
				o.HMAC.SecretRefs = bmcv2.HMACSecretRefs{}
			}
			for _, ref := range refs {
				if err := sameNamespace("HMAC Secret", ref.Namespace, ref.Name, namespace); err != nil {
					return nil, err
				}
				// Rufio reads the key "secret" of an HMAC Secret.
				o.HMAC.SecretRefs[bmcv2.HMACAlgorithm(alg)] = append(o.HMAC.SecretRefs[bmcv2.HMACAlgorithm(alg)], bmcv2.SecretKeyReference{Name: ref.Name, Key: "secret"})
			}
		}
	}
	return o, nil
}

func copyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	return maps.Clone(in)
}
