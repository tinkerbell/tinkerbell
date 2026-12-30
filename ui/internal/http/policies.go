package webhttp

import (
	"encoding/json"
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
	nameSingularPolicy = "Policy"
	namePluralPolicy   = "Policies"
)

// HandlePolicyList handles the policy list page route.
func HandlePolicyList(c *gin.Context, log logr.Logger) { //nolint:dupl // each kind has its own list handlers, as the kinds before it do.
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

	var policies []webtpl.Policy

	policyList, err := kubeClient.ListPolicies(ctx, selectedNamespace)
	if err != nil {
		log.V(1).Info("Failed to list "+namePluralPolicy, "error", err)
		if HandleAuthError(c, err, log) {
			return
		}
	} else {
		for _, policy := range policyList.Items {
			policies = append(policies, toPolicyRow(policy))
		}
	}

	policyPageData := GetPaginatedPolicies(policies, page, itemsPerPage)

	if IsHTMXRequest(c) {
		component := webtpl.PolicyTableContent(policyPageData)
		c.Header("Content-Type", "text/html")
		RenderComponent(c.Request.Context(), c.Writer, component, log)
		return
	}

	cfg := webtpl.PageConfig{
		BaseURL:    GetBaseURL(c),
		Namespaces: namespaces,
	}
	component := webtpl.PolicyPage(cfg, policyPageData)
	c.Header("Content-Type", "text/html")
	RenderComponent(c.Request.Context(), c.Writer, component, log)
}

// HandlePolicyData handles the policy data endpoint (HTMX partial).
func HandlePolicyData(c *gin.Context, log logr.Logger) {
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

	var policies []webtpl.Policy

	policyList, err := kubeClient.ListPolicies(ctx, selectedNamespace)
	if err != nil {
		log.V(1).Info("Failed to list "+namePluralPolicy, "error", err)
		if HandleAuthError(c, err, log) {
			return
		}
	} else {
		for _, policy := range policyList.Items {
			policies = append(policies, toPolicyRow(policy))
		}
	}

	policyPageData := GetPaginatedPolicies(policies, page, itemsPerPage)

	component := webtpl.PolicyTableContent(policyPageData)
	c.Header("Content-Type", "text/html")
	RenderComponent(c.Request.Context(), c.Writer, component, log)
}

// HandlePolicyDetail handles the policy detail page route.
func HandlePolicyDetail(c *gin.Context, log logr.Logger) {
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

	policy, err := kubeClient.GetPolicy(ctx, namespace, name)
	if err != nil {
		log.V(1).Info("Failed to fetch "+nameSingularPolicy, "namespace", namespace, "name", name, "error", err)
		if HandleAuthError(c, err, log) {
			return
		}
		cfg := webtpl.PageConfig{
			BaseURL:    GetBaseURL(c),
			Namespaces: namespaces,
		}
		component := webtpl.NotFoundPage(cfg, nameSingularPolicy, name, namespace, "/policies", namePluralPolicy, fmt.Sprintf("This %s may have been deleted.", nameSingularPolicy))
		c.Header("Content-Type", "text/html")
		c.Status(404)
		RenderComponent(ctx, c.Writer, component, log)
		return
	}

	yamlBytes, _ := yaml.Marshal(policy)
	specYAML, _ := yaml.Marshal(&policy.Spec)

	policyDetail := webtpl.PolicyDetail{
		Name:        policy.Name,
		Namespace:   policy.Namespace,
		CreatedAt:   policy.GetCreationTimestamp().Format("2006-01-02 15:04:05"),
		Labels:      policy.Labels,
		Annotations: policy.Annotations,
		Details: []webtpl.InfoRow{
			{Name: "Workflow Auto-Creation Rules", Value: strconv.Itoa(len(workflowRules(policy)))},
			{Name: "Reference Access", Value: yesNo(policy.Spec.ReferenceAccess != nil)},
		},
		SpecYAML: string(specYAML),
		YAML:     string(yamlBytes),
	}
	for _, r := range workflowRules(policy) {
		policyDetail.Rules = append(policyDetail.Rules, toPolicyWorkflowRule(r, policy.Namespace))
	}
	if ra := policy.Spec.ReferenceAccess; ra != nil {
		if b, err := yaml.Marshal(ra); err == nil {
			policyDetail.ReferenceAccessYAML = string(b)
		}
	}

	cfg := webtpl.PageConfig{
		BaseURL:    GetBaseURL(c),
		Namespaces: namespaces,
	}
	component := webtpl.PolicyDetailPage(cfg, policyDetail)
	c.Header("Content-Type", "text/html")
	RenderComponent(c.Request.Context(), c.Writer, component, log)
}

// toPolicyRow converts a Policy resource into its list-view representation.
func toPolicyRow(policy tinkv1alpha2.Policy) webtpl.Policy {
	return webtpl.Policy{
		Name:            policy.Name,
		Namespace:       policy.Namespace,
		WorkflowRules:   len(workflowRules(&policy)),
		ReferenceAccess: policy.Spec.ReferenceAccess != nil,
		CreatedAt:       policy.GetCreationTimestamp().Format("2006-01-02 15:04:05"),
	}
}

// workflowRules returns the workflowAutoCreation rules of a Policy.
func workflowRules(policy *tinkv1alpha2.Policy) []tinkv1alpha2.WorkflowRule {
	if policy.Spec.WorkflowAutoCreation == nil {
		return nil
	}
	return policy.Spec.WorkflowAutoCreation.Rules
}

// toPolicyWorkflowRule describes a workflowAutoCreation rule of a Policy in namespace.
func toPolicyWorkflowRule(r tinkv1alpha2.WorkflowRule, namespace string) webtpl.PolicyWorkflowRule {
	out := webtpl.PolicyWorkflowRule{Name: r.Name, Priority: r.Priority}
	if b, err := json.MarshalIndent(r.AttributesPattern, "", "  "); err == nil {
		out.Patterns = append(out.Patterns, string(b))
	}
	cfg := r.Config
	out.Config = []webtpl.InfoRow{
		{Name: "Disabled", Value: yesNo(cfg.Disabled != nil && *cfg.Disabled)},
		{Name: "Add Attributes", Value: yesNo(cfg.AddAttributes)},
		{Name: "Timeout", Value: seconds(cfg.TimeoutSeconds)},
		{Name: "References", Value: strings.Join(slices.Sorted(maps.Keys(cfg.References)), ", ")},
		{Name: "Environment", Value: keyValues(cfg.Env)},
		{Name: "Vars", Value: keyValues(cfg.Vars)},
	}
	for _, t := range cfg.Tasks {
		out.Tasks = append(out.Tasks, webtpl.TaskRef{Task: t.Name, Name: t.TaskRef.Name, Namespace: namespace, Timeout: seconds(t.TimeoutSeconds)})
	}
	return out
}

// keyValues returns m as "key=value" pairs in key order.
func keyValues(m map[string]string) string {
	pairs := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		pairs = append(pairs, k+"="+m[k])
	}
	return strings.Join(pairs, ", ")
}

// yesNo formats a flag for display.
func yesNo(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}
