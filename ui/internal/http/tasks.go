package webhttp

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-logr/logr"
	tinkv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	webtpl "github.com/tinkerbell/tinkerbell/ui/templates"
	"sigs.k8s.io/yaml"
)

const (
	nameSingularTinkTask = "Task"
	namePluralTinkTask   = "Tasks"
)

// HandleTaskList handles the task list page route.
func HandleTaskList(c *gin.Context, log logr.Logger) { //nolint:dupl // each kind has its own list handlers, as the kinds before it do.
	ctx := c.Request.Context()
	kubeClient, err := GetKubeClientFromGinContext(c)
	if err != nil {
		log.Error(err, "Failed to get kube client")
		if HandleAuthError(c, err, log) {
			return
		}
		c.String(500, "Internal server error")
		return
	}
	namespaces := GetKubeNamespaces(ctx, c, kubeClient, log)
	selectedNamespace := GetSelectedNamespace(c, namespaces)

	pageStr := c.DefaultQuery("page", "1")
	page, err := strconv.Atoi(pageStr)
	if err != nil {
		page = 1
	}

	itemsPerPageStr := c.DefaultQuery("per_page", strconv.Itoa(DefaultItemsPerPage))
	itemsPerPage, _ := strconv.Atoi(itemsPerPageStr)
	itemsPerPage = ValidateItemsPerPage(itemsPerPage)

	var tasks []webtpl.Task

	taskList, err := kubeClient.ListTasks(ctx, selectedNamespace)
	if err != nil {
		log.V(1).Info("Failed to list "+namePluralTinkTask, "error", err)
		if HandleAuthError(c, err, log) {
			return
		}
	} else {
		for _, task := range taskList.Items {
			tasks = append(tasks, toTaskRow(task))
		}
	}

	taskPageData := GetPaginatedTasks(tasks, page, itemsPerPage)

	if IsHTMXRequest(c) {
		component := webtpl.TaskTableContent(taskPageData)
		c.Header("Content-Type", "text/html")
		RenderComponent(c.Request.Context(), c.Writer, component, log)
		return
	}

	cfg := webtpl.PageConfig{
		BaseURL:    GetBaseURL(c),
		Namespaces: namespaces,
	}
	component := webtpl.TaskPage(cfg, taskPageData)
	c.Header("Content-Type", "text/html")
	RenderComponent(c.Request.Context(), c.Writer, component, log)
}

// HandleTaskData handles the task data endpoint (HTMX partial).
func HandleTaskData(c *gin.Context, log logr.Logger) {
	ctx := c.Request.Context()
	kubeClient, err := GetKubeClientFromGinContext(c)
	if err != nil {
		log.Error(err, "Failed to get kube client")
		if HandleAuthError(c, err, log) {
			return
		}
		c.String(500, "Internal server error")
		return
	}
	selectedNamespace := c.Query("namespace")

	pageStr := c.DefaultQuery("page", "1")
	page, err := strconv.Atoi(pageStr)
	if err != nil {
		page = 1
	}

	itemsPerPageStr := c.DefaultQuery("per_page", strconv.Itoa(DefaultItemsPerPage))
	itemsPerPage, _ := strconv.Atoi(itemsPerPageStr)
	itemsPerPage = ValidateItemsPerPage(itemsPerPage)

	var tasks []webtpl.Task

	taskList, err := kubeClient.ListTasks(ctx, selectedNamespace)
	if err != nil {
		log.V(1).Info("Failed to list "+namePluralTinkTask, "error", err)
		if HandleAuthError(c, err, log) {
			return
		}
	} else {
		for _, task := range taskList.Items {
			tasks = append(tasks, toTaskRow(task))
		}
	}

	taskPageData := GetPaginatedTasks(tasks, page, itemsPerPage)

	component := webtpl.TaskTableContent(taskPageData)
	c.Header("Content-Type", "text/html")
	RenderComponent(c.Request.Context(), c.Writer, component, log)
}

// HandleTaskDetail handles the task detail page route.
func HandleTaskDetail(c *gin.Context, log logr.Logger) {
	ctx := c.Request.Context()
	namespace := c.Param("namespace")
	name := c.Param("name")

	kubeClient, err := GetKubeClientFromGinContext(c)
	if err != nil {
		log.Error(err, "Failed to get kube client")
		if HandleAuthError(c, err, log) {
			return
		}
		c.String(500, "Internal server error")
		return
	}
	namespaces := GetKubeNamespaces(ctx, c, kubeClient, log)

	task, err := kubeClient.GetTask(ctx, namespace, name)
	if err != nil {
		log.V(1).Info("Failed to fetch "+nameSingularTinkTask, "namespace", namespace, "name", name, "error", err)
		if HandleAuthError(c, err, log) {
			return
		}
		cfg := webtpl.PageConfig{
			BaseURL:    GetBaseURL(c),
			Namespaces: namespaces,
		}
		component := webtpl.NotFoundPage(cfg, nameSingularTinkTask, name, namespace, "/tasks", namePluralTinkTask, fmt.Sprintf("This %s may have been deleted.", nameSingularTinkTask))
		c.Header("Content-Type", "text/html")
		c.Status(404)
		RenderComponent(ctx, c.Writer, component, log)
		return
	}

	yamlBytes, _ := yaml.Marshal(task)
	specYAML, _ := yaml.Marshal(&task.Spec)

	taskDetail := webtpl.TaskDetail{
		Name:        task.Name,
		Namespace:   task.Namespace,
		CreatedAt:   task.GetCreationTimestamp().Format("2006-01-02 15:04:05"),
		Labels:      task.Labels,
		Annotations: task.Annotations,
		Details: []webtpl.InfoRow{
			{Name: "Actions", Value: strconv.Itoa(len(task.Spec.Actions))},
			{Name: "Volumes", Value: joinStrings(task.Spec.Volumes)},
		},
		Env:        mapRows(task.Spec.Env),
		Vars:       mapRows(task.Spec.Vars),
		References: referenceRows(task.Spec.References),
		SpecYAML:   string(specYAML),
		YAML:       string(yamlBytes),
	}
	for _, a := range task.Spec.Actions {
		taskDetail.Actions = append(taskDetail.Actions, toTaskAction(a))
	}

	cfg := webtpl.PageConfig{
		BaseURL:    GetBaseURL(c),
		Namespaces: namespaces,
	}
	component := webtpl.TaskDetailPage(cfg, taskDetail)
	c.Header("Content-Type", "text/html")
	RenderComponent(c.Request.Context(), c.Writer, component, log)
}

// toTaskRow converts a Task resource into its list-view representation.
func toTaskRow(task tinkv1alpha2.Task) webtpl.Task {
	return webtpl.Task{
		Name:      task.Name,
		Namespace: task.Namespace,
		Actions:   len(task.Spec.Actions),
		CreatedAt: task.GetCreationTimestamp().Format("2006-01-02 15:04:05"),
	}
}

// toTaskAction describes an Action of a Task for the detail page.
func toTaskAction(a tinkv1alpha2.Action) webtpl.TaskAction {
	out := webtpl.TaskAction{
		Name:    a.Name,
		Image:   a.Image,
		Command: strings.TrimSpace(a.Command + " " + strings.Join(a.Args, " ")),
		Timeout: seconds(a.TimeoutSeconds),
	}
	if a.If != "" {
		out.Details = append(out.Details, "if "+a.If)
	}
	if a.Retries != nil && *a.Retries > 0 {
		out.Details = append(out.Details, "retries: "+strconv.Itoa(int(*a.Retries)))
	}
	if a.Background != nil && *a.Background {
		out.Details = append(out.Details, "runs in the background")
	}
	if a.Namespaces.PID != "" {
		out.Details = append(out.Details, "pid namespace: "+a.Namespaces.PID)
	}
	if a.Namespaces.Network != "" {
		out.Details = append(out.Details, "network namespace: "+a.Namespaces.Network)
	}
	for _, k := range slices.Sorted(maps.Keys(a.Env)) {
		out.Details = append(out.Details, k+"="+a.Env[k])
	}
	for _, v := range a.Volumes {
		out.Details = append(out.Details, "volume "+string(v))
	}
	return out
}

// seconds formats an optional number of seconds, empty when unset.
func seconds(p *int64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatInt(*p, 10) + "s"
}

// joinStrings joins string-like values, such as volumes, for display.
func joinStrings[T ~string](in []T) string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, string(s))
	}
	return strings.Join(out, ", ")
}

// mapRows returns one row per key of m, in key order.
func mapRows(m map[string]string) []webtpl.InfoRow {
	rows := make([]webtpl.InfoRow, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		rows = append(rows, webtpl.InfoRow{Name: k, Value: m[k]})
	}
	return rows
}

// referenceRows describes references, one row per reference name.
func referenceRows(refs map[string]tinkv1alpha2.Reference) []webtpl.InfoRow {
	rows := make([]webtpl.InfoRow, 0, len(refs))
	for _, name := range slices.Sorted(maps.Keys(refs)) {
		r := refs[name]
		resource := r.Resource
		if r.Group != "" {
			resource += "." + r.Group
		}
		if r.Version != "" {
			resource += "/" + r.Version
		}
		rows = append(rows, webtpl.InfoRow{Name: name, Value: resource + " " + r.Name})
	}
	return rows
}
