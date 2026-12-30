package conversion

import (
	"bytes"
	"strings"
	"testing"
	"text/template"

	"github.com/google/go-cmp/cmp"
	"gopkg.in/yaml.v3"
)

const ifHeader = `version: "0.1"
name: x
tasks:
  - name: t
    worker: "{{.device_1}}"
    actions:
`

// renderedAction is what an Agent is told to run, whichever version rendered it.
type renderedAction struct {
	Name    string
	Image   string
	Command []string
	Env     map[string]string
	Volumes []string
}

func execute(t *testing.T, text string, data map[string]any) string {
	t.Helper()
	tpl, err := template.New("t").Option("missingkey=error").Funcs(testFuncs()).Parse(text)
	if err != nil {
		t.Fatalf("parsing %q: %v", text, err)
	}
	var b bytes.Buffer
	if err := tpl.Execute(&b, data); err != nil {
		t.Fatalf("rendering %q: %v", text, err)
	}
	return b.String()
}

// asV1Alpha1 renders a Template as the v1alpha1 engine does: the whole document, then the YAML.
func asV1Alpha1(t *testing.T, data string, vars map[string]any) [][]renderedAction {
	t.Helper()
	var wf tplWorkflow
	if err := yaml.Unmarshal([]byte(execute(t, data, vars)), &wf); err != nil {
		t.Fatalf("v1alpha1 YAML: %v", err)
	}
	var out [][]renderedAction
	for _, task := range wf.Tasks {
		var actions []renderedAction
		for _, a := range task.Actions {
			actions = append(actions, renderedAction{Name: a.Name, Image: a.Image, Command: a.Command, Env: a.Environment, Volumes: a.Volumes})
		}
		out = append(out, actions)
	}
	return out
}

// asV1Alpha2 renders the Tasks a Template converts to as the v1alpha2 engine does: each string
// field, leaving out the actions whose if field does not render "true".
func asV1Alpha2(t *testing.T, c *TemplateConversion, vars map[string]any) [][]renderedAction {
	t.Helper()
	data := map[string]any{"workflow": map[string]any{"spec": map[string]any{"vars": vars}}}
	render := func(s string) string { return execute(t, s, data) }
	var out [][]renderedAction
	for _, task := range c.Tasks {
		var actions []renderedAction
		for _, a := range task.Spec.Actions {
			if cond := render(a.If); cond != "" && !strings.EqualFold(cond, "true") {
				continue
			}
			ra := renderedAction{Name: a.Name, Image: render(a.Image)}
			if a.Command != "" {
				ra.Command = append(ra.Command, render(a.Command))
			}
			for _, arg := range a.Args {
				ra.Command = append(ra.Command, render(arg))
			}
			for k, v := range a.Env {
				if ra.Env == nil {
					ra.Env = map[string]string{}
				}
				ra.Env[k] = render(v)
			}
			for _, v := range a.Volumes {
				ra.Volumes = append(ra.Volumes, render(string(v)))
			}
			actions = append(actions, ra)
		}
		out = append(out, actions)
	}
	return out
}

// A Template with an if converts to Tasks that tell an Agent to run what the Template told it to,
// whatever the if decides.
func TestConvertTemplateIf(t *testing.T) {
	action := func(name string) string { return "      - name: " + name + "\n        image: img-" + name + "\n" }
	tests := map[string]struct {
		data string
		vars []map[string]any
		// ifs are the if fields of the first task's actions.
		ifs []string
	}{
		"around the last action": {
			data: ifHeader + action("always") + "{{- if .extra }}\n" + action("sometimes") + "{{- end }}\n",
			vars: []map[string]any{{"extra": "yes"}, {"extra": ""}, {"extra": true}, {"extra": false}},
			ifs:  []string{"", "{{if .workflow.spec.vars.extra}}true{{else}}false{{end}}"},
		},
		"around the first action, without trim markers": {
			data: ifHeader + "{{ if .extra }}\n" + action("sometimes") + "{{ end }}\n" + action("always"),
			vars: []map[string]any{{"extra": "yes"}, {"extra": ""}},
			ifs:  []string{"{{if .workflow.spec.vars.extra}}true{{else}}false{{end}}", ""},
		},
		"indented, around several actions": {
			data: ifHeader + action("a") + "      {{- if eq .arch \"arm64\" }}\n" + action("b") + action("c") + "      {{- end }}\n" + action("d"),
			vars: []map[string]any{{"arch": "arm64"}, {"arch": "amd64"}},
			ifs: []string{
				"", `{{if eq .workflow.spec.vars.arch "arm64"}}true{{else}}false{{end}}`,
				`{{if eq .workflow.spec.vars.arch "arm64"}}true{{else}}false{{end}}`, "",
			},
		},
		"else": {
			data: ifHeader + "{{- if .uefi }}\n" + action("efi") + "{{- else }}\n" + action("bios") + "{{- end }}\n" + action("reboot"),
			vars: []map[string]any{{"uefi": true}, {"uefi": false}},
			ifs: []string{
				"{{if .workflow.spec.vars.uefi}}true{{else}}false{{end}}",
				"{{if .workflow.spec.vars.uefi}}false{{else}}true{{end}}", "",
			},
		},
		"else if": {
			data: ifHeader + "{{- if eq .os \"talos\" }}\n" + action("talos") + "{{- else if eq .os \"ubuntu\" }}\n" + action("ubuntu") +
				"{{- else }}\n" + action("other") + "{{- end }}\n",
			vars: []map[string]any{{"os": "talos"}, {"os": "ubuntu"}, {"os": "flatcar"}},
			ifs: []string{
				`{{if eq .workflow.spec.vars.os "talos"}}true{{else}}false{{end}}`,
				`{{if and (not (eq .workflow.spec.vars.os "talos")) (eq .workflow.spec.vars.os "ubuntu")}}true{{else}}false{{end}}`,
				`{{if and (not (eq .workflow.spec.vars.os "talos")) (not (eq .workflow.spec.vars.os "ubuntu"))}}true{{else}}false{{end}}`,
			},
		},
		"an if in an if": {
			data: ifHeader + "{{- if .outer }}\n" + action("a") + "{{- if .inner }}\n" + action("b") + "{{- end }}\n" + action("c") + "{{- end }}\n",
			vars: []map[string]any{
				{"outer": true, "inner": true},
				{"outer": true, "inner": false},
				{"outer": false, "inner": true},
				{"outer": false, "inner": false},
			},
			ifs: []string{
				"{{if .workflow.spec.vars.outer}}true{{else}}false{{end}}",
				"{{if and (.workflow.spec.vars.outer) (.workflow.spec.vars.inner)}}true{{else}}false{{end}}",
				"{{if .workflow.spec.vars.outer}}true{{else}}false{{end}}",
			},
		},
		// The inner variable is read only when the outer condition holds, as in the Template.
		"an if in an if that reads a variable that is not always there": {
			data: ifHeader + action("a") + "{{- if .outer }}\n{{- if .inner }}\n" + action("b") + "{{- end }}\n{{- end }}\n",
			vars: []map[string]any{{"outer": true, "inner": true}, {"outer": false}},
		},
		"a comment and an empty line after the if": {
			data: ifHeader + "{{- if .extra }}\n" + action("sometimes") + "{{- end }}\n\n      # then always\n" + action("always"),
			vars: []map[string]any{{"extra": true}, {"extra": false}},
		},
		"in the second task": {
			data: ifHeader + action("a") + "  - name: u\n    worker: \"{{.device_1}}\"\n    actions:\n{{- if .extra }}\n" + action("b") + "{{- end }}\n" + action("c"),
			vars: []map[string]any{{"extra": true}, {"extra": false}},
			ifs:  []string{""},
		},
		"an if that holds nothing": {
			data: ifHeader + action("a") + "{{ if .extra }}\n{{ end }}\n",
			vars: []map[string]any{{"extra": true}, {"extra": false}},
			ifs:  []string{""},
		},
		"in a value": {
			data: ifHeader + "      - name: a\n        image: \"img:{{ if .debug }}debug{{ else }}{{ .tag }}{{ end }}\"\n" +
				"        command: [\"sh\", \"-c\", \"echo {{ if .debug }}on{{ end }}\"]\n" +
				"        environment:\n          PORT: {{ if .tls }}443{{ else }}80{{ end }}\n" +
				"          MODE: '{{ if .debug }}{{ if .tls }}both{{ else }}debug{{ end }}{{ else }}plain{{ end }}'\n",
			vars: []map[string]any{
				{"debug": true, "tls": true, "tag": "v1"},
				{"debug": true, "tls": false, "tag": "v1"},
				{"debug": false, "tls": true, "tag": "v1"},
				{"debug": false, "tls": false, "tag": "v1"},
			},
			ifs: []string{""},
		},
		"in a value of an action that an if is around": {
			data: ifHeader + action("a") + "{{- if .extra }}\n      - name: b\n        image: \"{{ if .debug }}d{{ else }}p{{ end }}\"\n{{- end }}\n",
			vars: []map[string]any{{"extra": true, "debug": true}, {"extra": true, "debug": false}, {"extra": false, "debug": false}},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c, err := ConvertTemplate(tt.data, testFuncs())
			if err != nil {
				t.Fatalf("ConvertTemplate() error = %v", err)
			}
			if tt.ifs != nil {
				var got []string
				for _, a := range c.Tasks[0].Spec.Actions {
					got = append(got, a.If)
				}
				if d := cmp.Diff(tt.ifs, got); d != "" {
					t.Errorf("if fields (-want +got):\n%s", d)
				}
			}
			for _, vars := range tt.vars {
				vars["device_1"] = "52:54:00:00:00:01"
				if d := cmp.Diff(asV1Alpha1(t, tt.data, vars), asV1Alpha2(t, c, vars)); d != "" {
					t.Errorf("with %v, what runs (-v1alpha1 +v1alpha2):\n%s", vars, d)
				}
			}
		})
	}
}

// An if that v1alpha2 has no place for does not convert, and neither does one that could change the YAML.
func TestConvertTemplateIfNotConvertible(t *testing.T) {
	action := "      - name: a\n        image: i\n"
	tests := map[string]string{
		"around a task":             "version: \"0.1\"\nname: x\ntasks:\n{{- if .x }}\n  - name: t\n    worker: \"{{.device_1}}\"\n    actions:\n" + action + "{{- end }}\n",
		"around an action's fields": ifHeader + "      - name: a\n        image: i\n{{- if .x }}\n        timeout: 60\n{{- end }}\n",
		"around an environment variable": ifHeader + "      - name: a\n        image: i\n        environment:\n          A: b\n" +
			"{{- if .x }}\n          C: d\n{{- end }}\n",
		"around the end of an action and the next": ifHeader + "      - name: a\n{{- if .x }}\n        image: i\n      - name: b\n        image: j\n{{- end }}\n",
		"around the start of an action":            ifHeader + "{{- if .x }}\n      - name: a\n{{- end }}\n        image: i\n",
		"around a part of a list that goes on":     ifHeader + "{{- if .x }}\n      - name: a\n        image: i\n        command: [\"a\",\n{{- end }}\n          \"b\"]\n",
		"in a value of several lines":              ifHeader + "      - name: a\n        image: i\n        environment:\n          A: |\n            one\n{{- if .x }}\n            two\n{{- end }}\n",
		"around actions and the next task":         ifHeader + "{{- if .x }}\n" + action + "  - name: u\n    worker: w\n    actions:\n" + action + "{{- end }}\n",
		"the same action in both branches":         ifHeader + "{{- if .x }}\n" + action + "{{- else }}\n" + action + "{{- end }}\n",
		"a quoted value in each branch":            ifHeader + "      - name: a\n        image: {{ if .x }}\"a\"{{ else }}\"b\"{{ end }}\n",
		"a branch that starts a comment":           ifHeader + "      - name: a\n        image: i{{ if .x }} # not this{{ end }}\n",
		"a branch that ends the quotes":            ifHeader + "      - name: a\n        image: \"i{{ if .x }}\"{{ end }}\n",
		"a branch with a key":                      ifHeader + "      - name: a\n        image: {{ if .x }}i{{ else }}{image: j}{{ end }}\n",
		"a variable declared by the if":            ifHeader + "{{- if $v := .x }}\n" + action + "{{- end }}\n",
		"a variable declared by an if in a value":  ifHeader + "      - name: a\n        image: \"{{ if $v := .x }}{{ $v }}{{ end }}\"\n",
		"a variable without a v1alpha2 equivalent": ifHeader + "{{- if .Hardware.Metadata.Facility.FacilityCode }}\n" + action + "{{- end }}\n",
		"with":                        ifHeader + "{{- with .x }}\n" + action + "{{- end }}\n",
		"a range in an if":            ifHeader + "{{- if .x }}\n{{- range .y }}\n" + action + "{{- end }}\n{{- end }}\n",
		"a range in an if in a value": ifHeader + "      - name: a\n        image: \"{{ if .x }}{{ range .y }}a{{ end }}{{ end }}\"\n",
		"the worker":                  "version: \"0.1\"\nname: x\ntasks:\n  - name: t\n    worker: \"{{ if .x }}{{ .a }}{{ else }}{{ .b }}{{ end }}\"\n    actions:\n" + action,
		"an action name":              ifHeader + "      - name: \"a{{ if .x }}b{{ end }}\"\n        image: i\n",
		"anchors":                     ifHeader + "      - &first\n        name: a\n        image: i\n{{- if .x }}\n      - name: b\n        image: j\n{{- end }}\n",
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			c, err := ConvertTemplate(data, testFuncs())
			if !IsNotConvertible(err) {
				t.Fatalf("ConvertTemplate() = %+v, %v, want a NotConvertibleError", c, err)
			}
			t.Log(err)
		})
	}
}
