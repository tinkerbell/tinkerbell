# Auto Enrollment in Tinkerbell

This document explains how Tinkerbell's auto enrollment feature works, how to enable it, how to configure a WorkflowRuleSet, and how to discover Agent attributes.

## Overview

Auto enrollment automatically creates a Workflow for Tink Agents without having the need for a pre-existing Hardware object. This is accomplished by matching Agent attributes against a set of rules defined in a WorkflowRuleSet. This allows for dynamic creation of Workflows based on Agent characteristics, such as its serial number, MAC address, and other hardware details.

## How Auto Enrollment works

When an Agent connects to the Tink Server:

1. The Agent sends its attributes (serial numbers, MAC addresses, etc.) to the Tink server.
1. Check if there is a Hardware object with the `spec.agentID` that matches the Agent ID.
1. If no workflow exists for the Agent, and auto enrollment is enabled and no Hardware object exists or `Hardware.spec.auto.enrollmentEnabled=true`, Tink server:
   1. Iterates through the WorkflowRuleSets and checks for a rule that matches the Agent's attributes. If a Hardware object exists, only WorkflowRuleSets in its namespace are considered; with auto discovery, that is the auto discovery namespace.
   1. Creates a Workflow for the Agent based on the matched WorkflowRuleSet. See [Choosing between matching WorkflowRuleSets](#choosing-between-matching-workflowrulesets) for which one is used when several match.
1. The Tink Controller reconciles the new Workflow, and the Agent receives the first Workflow Action on its next poll.
1. The Agent executes the Workflow Actions.

> [!NOTE]  
> As Auto Enrollment requires the Tink Agent to connect to the Tink Server and the expectation is that no Hardware object exists, it is generally required that the `--dhcp-mode-v4` CLI flag or the `TINKERBELL_DHCP_MODE_V4` environment variable be set to `auto-proxy`.
> `auto-proxy` mode will get a Machine into the OSIE (CaptainOS or HookOS) and running the Tink Agent without needing a pre-existing Hardware object. See the [DHCP Boot Modes documentation](./DHCP_BOOT_MODES.md) for more details on the `auto-proxy` mode.

> [!Note]
> To create a Workflow object in Kubernetes using the Agent ID, we must follow the Kubernetes naming conventions. This means that the Workflow object name might be modified to fit the requirements, such as replacing invalid characters or truncating the name if it exceeds the maximum length. If the Agent ID is a MAC address, colon characters (`:`) will be replaced with dashes (`-`) to ensure the name is valid.

## How to enable Auto Enrollment

There is a CLI flag and an environment variable.

- **CLI flag**: `--tink-server-auto-enrollment-enabled=true`
- **Environment variable**: `TINKERBELL_TINK_SERVER_AUTO_ENROLLMENT_ENABLED=true`

In the Helm chart, use the following configuration in the `values.yaml` file:

```yaml
deployment:
  envs:
    tinkServer:
      autoEnrollmentEnabled: true
```

or set the Helm value from the CLI:

```bash
--set "deployment.envs.tinkServer.autoEnrollmentEnabled=true"
```

## How to configure a WorkflowRuleSet

WorkflowRuleSets are Kubernetes Custom Resource Definitions (CRDs). Here is an example WorkflowRuleSet.

```yaml
apiVersion: tinkerbell.org/v1alpha1
kind: WorkflowRuleSet
metadata:
  name: ruleset1
  namespace: tink-system
spec:
  rules:
  - '{"networkInterfaces": {"mac": [{"wildcard": "*"}]}}'
  workflow:
    addAttributes: true
    disabled: false
    template:
      agentValue: worker_id
      kvs:
        additional_value: im a value
      ref: sleep
```

### WorkflowRuleSet fields

- **rules [array]**: Rules is a list of Quamina patterns used to match against the attributes of an Agent. See [https://github.com/timbray/quamina/blob/main/PATTERNS.md](https://github.com/timbray/quamina/blob/main/PATTERNS.md) for more information on the required format. All rules are combined using the `OR` operator. If any rule matches, the corresponding Workflow will be created.
- **workflow [object]**: Workflow holds the data used to configure the created Workflow.
  - **addAttributes [boolean]**: This indicates if the Agent attributes should be added as an Annotation in the created Workflow.
  - **disabled [boolean]**: Disabled indicates whether the Workflow will be enabled or not when created.
  - **namespace [string]**: Deprecated. Workflows are always created in the WorkflowRuleSet's namespace. If set, it must be that namespace; a WorkflowRuleSet naming any other namespace is skipped, and Tink Server logs `skipping WorkflowRuleSet whose spec.workflow.namespace is not its own namespace`.
  - **template [object]**: Data related to the configuration of the Template used in the created Workflow.
    - **agentValue [string]**: A value used in the referenced Template for the `Task[].worker` value. For example: "`device_id`" or "`worker_id`".
    - **kvs [map]**: Key-value pairs usable in the referenced Template.
    - **ref [string]**: The name of a Template object used in the created Workflow.

### Choosing between matching WorkflowRuleSets

When more than one WorkflowRuleSet matches an Agent, Tink Server uses the one with the most rules that match the Agent's attributes.
If several WorkflowRuleSets match the same number of rules, the first one in alphabetical order of namespace, then name, is used.

This makes a catch-all WorkflowRuleSet possible. For example, given a WorkflowRuleSet named `server` with a rule that matches the MAC addresses of a set of servers, and a WorkflowRuleSet named `zzz-default` in the same namespace with a rule that matches any MAC address, each matches one rule for those servers, so `server` is used for them and `zzz-default` for every other Agent.

## How to configure a Policy

A `v1alpha2` Policy holds `workflowAutoCreation` rules. See [policy.yaml](v1alpha2/policy.yaml) for an example. Each rule has a `name`, a `priority`, one `attributesPattern` and the `config` of the Workflow it creates.

- A Policy rule enrolls only an Agent that has a Hardware object, and only a Policy in that Hardware's namespace is considered. The Workflow's Tasks target the Hardware. An Agent without a Hardware is enrolled by a WorkflowRuleSet.
- `attributesPattern` is one [Quamina pattern](https://github.com/timbray/quamina/blob/main/PATTERNS.md). It is matched against the Agent's attributes in the shape of `Hardware.status.attributes.inBand`, not the shape WorkflowRuleSets match.
- `config.disabled: true` creates the Workflow with the `tinkerbell.org/disabled` annotation. Remove the annotation to let it run.
- A rule without `config.tasks` is skipped.

When Policy rules and WorkflowRuleSets both match, the highest `priority` wins. A WorkflowRuleSet has priority 0. Of equal priority, the first in alphabetical order of namespace, then name, is used.

The Tink Controller translates a WorkflowRuleSet to a Policy when it can (see the [v1alpha2 migration](v1alpha2/MIGRATION.md#translated-kinds)). For an Agent that has a Hardware, such a WorkflowRuleSet is evaluated as its Policy, not twice.

## How to discover Agent attributes

When starting out, it is recommended to create a WorkflowRuleSet that matches all Agents and disables running of a Workflow. This will create a disabled Workflow for each Agent that connects to Tink server. The Workflow will contain the Agent's attributes as an Annotation (`tinkerbell.org/agent-attributes`), which can be inspected to determine the Agent's characteristics for use in creating more specific rules. Attributes can be inspected using the following command:

```bash
kubectl get wf -n <namespace> enrollment-<agent id> -o jsonpath='{.metadata.annotations.tinkerbell\.org/agent-attributes}' | jq
```

Once familiar with the attributes, you can create more specific WorkflowRuleSets to match your environment.

> [!NOTE]  
> A disabled Workflow can be enabled using the following command:  
> `kubectl patch wf -n <namespace> enrollment-<agent id> -p '{"spec":{"disabled":false}}' --type merge`

### Example of Agent attributes

The following is an example of the attributes data structure and data types of an Agent. See also the [Go struct definition](/pkg/data/attributes.go).

```json
{
  "cpu": {
    "totalCores": 4,
    "totalThreads": 8,
    "processors": [
      {
        "id": 0,
        "cores": 4,
        "threads": 8,
        "vendor": "GenuineIntel",
        "model": "11th Gen Intel(R) Core(TM) i5-1145G7E @ 2.60GHz",
        "capabilities": [
          "fpu",
        ]
      }
    ]
  },
  "memory": {
    "total": "32GB",
    "usable": "31GB"
  },
  "blockDevices": [
    {
      "name": "nvme0n1",
      "controllerType": "NVMe",
      "driveType": "SSD",
      "size": "239GB",
      "physicalBlockSize": "512B",
      "vendor": "unknown",
      "model": "KINGSTON ABCDEF-01"
    }
  ],
  "networkInterfaces": [
    {
      "name": "docker0",
      "mac": "",
      "speed": "10000Mb/s",
      "enabledCapabilities": [
        "tx-checksumming",
      ]
    },
    {
      "name": "eno1",
      "mac": "de:ad:be:ef:00:00",
      "speed": "1000Mb/s",
      "enabledCapabilities": [
        "auto-negotiation",
      ]
    }
  ],
  "pciDevices": [
    {
      "vendor": "Intel Corporation",
      "product": "11th Gen Core Processor Host Bridge/DRAM Registers",
      "class": "Bridge"
    },
    {
      "vendor": "Intel Corporation",
      "product": "11th Gen Core Processor PCIe Controller",
      "class": "Bridge",
      "driver": "pcieport"
    }
  ],
  "gpu": [
    {
      "vendor": "NVIDIA Corporation",
      "product": "GP107 [GeForce GTX 1050 Ti]",
      "class": "Display controller",
      "driver": "GP107"
    }
  ],
  "chassis": {
    "serial": "To Be Filled By O.E.M.",
    "vendor": "To Be Filled By O.E.M."
  },
  "bios": {
    "vendor": "American Megatrends International, LLC.",
    "version": "11.2233",
    "releaseDate": "12/13/2021"
  },
  "baseboard": {
    "vendor": "example vendor",
    "product": "ABC-DEF",
    "version": "",
    "serialNumber": "xxxxxxx"
  },
  "product": {
    "name": "abcd123",
    "vendor": "example vendor",
    "serialNumber": "xxxxxxx"
  }
}
```

## Workflow Creation

When a matching WorkflowRuleSet is found, a Workflow is created with the following:

1. The name is prefixed by `enrollment-`.
1. The namespace is the WorkflowRuleSet's namespace.
1. The owner reference is set to the matching WorkflowRuleSet.
1. If enabled adds Agent attributes as an annotation.

Given this example WorkflowRuleSet:

```yaml
apiVersion: tinkerbell.org/v1alpha1
kind: WorkflowRuleSet
metadata:
  name: ruleset1
  namespace: tink-system
spec:
  rules:
  - '{"networkInterfaces": {"mac": [{"wildcard": "*"}]}}'
  workflow:
    addAttributes: true
    disabled: false
    template:
      agentValue: worker_id
      kvs:
        additional_value: im a value
      ref: example
```

The following Workflow will be created for any Agent:

```yaml
apiVersion: tinkerbell.org/v1alpha1
kind: Workflow
metadata:
  name: enrollment-hello123456
  namespace: tink-system
  ownerReferences:
  - apiVersion: tinkerbell.org/v1alpha1
    kind: WorkflowRuleSet
    name: ruleset1
    uid: a8a6e8a7-6a8c-4fee-bcba-2318e4b7ae5b
  resourceVersion: "374571"
  uid: f81d3e11-d9c7-46bd-aa0b-fbfa16c90ca4
spec:
  disabled: false
  hardwareMap:
    additional_value: im a value
    worker_id: hello123456
  templateRef: example
```

## Troubleshooting

Common issues:

1. **No matching WorkflowRuleSet found**
   - Verify the agent attributes match at least one rule
   - Check rules syntax for errors
   - Check that `spec.workflow.namespace` is empty or the WorkflowRuleSet's own namespace
   - If the Agent has a Hardware object, check that the WorkflowRuleSet is in the Hardware's namespace
   - Enable debug logging on the server

2. **Workflow creation fails**
   - Check permissions for creating workflows in the target namespace
   - Verify the template referenced in the rule set exists

3. **Workflow not running**
   - Check that the workflow controller is running
   - Verify the workflow is not disabled
   - Check the template is valid

Useful commands:

```bash
# List WorkflowRuleSets
kubectl get workflowrulesets

# Describe a WorkflowRuleSet
kubectl describe workflowruleset <name>

# Check server logs
kubectl logs -l app=tinkerbell
```
