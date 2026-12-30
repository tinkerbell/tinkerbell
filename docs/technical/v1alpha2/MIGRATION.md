# Moving from v1alpha1 to v1alpha2

Tinkerbell reads and stores its objects as `v1alpha2` and still serves `v1alpha1`, so existing clients, manifests and scripts keep working while they move to `v1alpha2`. This document describes how the two versions relate, how to install the CRDs, what happens to the objects that are already stored, and what does not carry over.

## Kinds

| v1alpha1 | v1alpha2 | How |
| --- | --- | --- |
| `Hardware` | `Hardware` | Same object, served in both versions |
| `Workflow` | `Workflow` | Same object, served in both versions |
| `bmc.tinkerbell.org` `Job` | `bmc.tinkerbell.org` `Job` | Same object, served in both versions |
| `Template` | `Task` | Translated when possible, and then deleted, see [Translated kinds](#translated-kinds) |
| `WorkflowRuleSet` | `Policy` | Translated when possible, and then deleted |
| `bmc.tinkerbell.org` `Machine` | `Hardware.spec.bmc` | Moved into the Hardware that refers to it, and then deleted, see [Kinds that were several objects](#kinds-that-were-several-objects) |
| `bmc.tinkerbell.org` `Task` | `bmc.tinkerbell.org` `Job` | The Tasks of a Job are moved into the Job's status. A Task on its own is replaced by a Job of its name once it has ended. Both are then deleted |

`Template`, `WorkflowRuleSet`, bmc `Machine` and bmc `Task` exist in `v1alpha1` only. Tinkerbell replaces every object of these four kinds with its `v1alpha2` form and deletes it, so that none is left when the migration is over. An object that cannot be replaced stays and says why, see [When nothing of v1alpha1 is left](#when-nothing-of-v1alpha1-is-left).

## Conversion

The Hardware, Workflow and Job CRDs serve `v1alpha1` and `v1alpha2` and store `v1alpha2`. The API server converts between the two by calling Tinkerbell's conversion webhook, which Tinkerbell serves at `/convert` when `--webhook-cert-path` names a directory with the webhook's `tls.crt` and `tls.key` (`--webhook-port`, 9443 by default).

The `v1alpha2` types are the conversion hub, and the `v1alpha1` types convert to and from them (`ConvertTo` and `ConvertFrom` in the `api/v1alpha1` packages), as in a [Kubebuilder multi-version API](https://book.kubebuilder.io/multiversion-tutorial/conversion-concepts). `make manifests` generates the CRDs of each version on their own, into `crd/bases/v1alpha1` and `crd/bases/v1alpha2`: every CRD there serves and stores one version. A CRD that serves both is built where it is installed. It is the `v1alpha2` CRD with the `v1alpha1` version added to `spec.versions`, which `crd.Merge` does in Go and `templates/crds.yaml` in the Helm chart. controller-gen has no marker for a CRD's `spec.conversion`, so the Helm chart adds that too.

The conversions of the fields are generated. `make generate-conversions` runs [conversion-gen](https://pkg.go.dev/k8s.io/code-generator/cmd/conversion-gen) on the `api/v1alpha1` packages, whose `doc.go` names the `v1alpha2` package they convert to in a `+k8s:conversion-gen` tag, and writes their `zz_generated.conversion.go`. conversion-gen pairs the types of the two versions, and their fields, by name. Where the versions differ, the conversion is a hand-written `Convert_<version>_<Type>_To_<version>_<Type>` function in `conversion.go`: conversion-gen finds it by its name and calls it from the code it generates. A `v1alpha1` type that shares its name with an unrelated `v1alpha2` type, or that converts one way only, is tagged `+k8s:conversion-gen=false`. A bmc `Machine` has no `v1alpha2` version, and `Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC` converts it to the `spec.bmc` of a Hardware.

A conversion records what the other version cannot represent in an annotation on the object it produces: `conversion.tinkerbell.org/v1alpha1` on `v1alpha2` objects and `conversion.tinkerbell.org/v1alpha2` on `v1alpha1` objects. An object that is not changed in between converts back exactly as it was. When it is changed, the change wins. Do not edit these annotations.

## Installing the CRDs

### Helm chart

The chart installs the CRDs (`crds.enabled`) and the webhook (`webhook.enabled`): a Service for the API server to call, and a [cert-manager](https://cert-manager.io) `Issuer` and `Certificate` for the webhook's certificate. cert-manager must be installed in the cluster. It also injects the certificate's CA into the CRDs.

The chart keeps the CRDs when the release is uninstalled, because deleting a CRD deletes its objects.

The chart does not install `v1alpha1` (`crds.v1alpha1`, default `false`): it leaves out the CRDs of the four kinds only `v1alpha1` has, and installs Hardware, Workflow and Job with `v1alpha1` listed and not served. A new cluster has the `v1alpha2` API alone that way.

A cluster that has `v1alpha1` keeps it through an upgrade. The CRDs of the four kinds stay as they are, and the chart goes on serving `v1alpha1` of the other three for as long as the cluster does, which it reads from the cluster. Tinkerbell takes `v1alpha1` out once nothing of it is left, see [The cleanup](#the-cleanup), and from then on the chart leaves it out. Set `crds.v1alpha1` to `true` to install `v1alpha1`, and when the chart is rendered without a cluster to read (`helm template`, or a tool that renders that way) for a cluster that still uses `v1alpha1`: the chart cannot see that there, and would stop serving it.

With `crds.storageVersionMigration` (default `true`) the chart also creates a `StorageVersionMigration` for Hardware, Workflow and Job, in a cluster that has the `storagemigration.k8s.io/v1` API, as Kubernetes 1.37 does. See [Objects stored as v1alpha1](#objects-stored-as-v1alpha1).

#### Upgrading a release whose CRDs Tinkerbell installed

Earlier versions of the chart left the CRDs to Tinkerbell (`--enable-crd-migrations`), so they exist and belong to no release. Helm refuses to replace them unless it is told to adopt them, and, when it applies server-side (the default from Helm 4), to take their fields from Tinkerbell's field manager:

```bash
helm upgrade <release> <chart> --namespace <namespace> --values <values file> --take-ownership --force-conflicts
```

Only the first upgrade needs the two flags. cert-manager has to be installed before it. Without `--take-ownership`, Helm stops with `invalid ownership metadata`. Without `--force-conflicts`, Helm 4 reports a conflict with the field manager `Tinkerbell CLI` on `.spec.versions` and has by then replaced the Deployment: the new Tinkerbell does not start (`no matches for kind "Hardware" in version "tinkerbell.org/v1alpha2"`) until the upgrade is repeated with the flag.

### Without the chart

When the chart must not create cluster-scoped resources (`crds.enabled: false`), apply the CRDs as it renders them, with the conversion webhook configured for the release's name and namespace:

```bash
helm template <release> <chart> --namespace <namespace> --values <values file> --set crds.enabled=true --show-only templates/crds.yaml | kubectl apply -f -
```

`helm template` reads no cluster. Add `--set crds.v1alpha1=true` for a cluster that still uses `v1alpha1`, or the CRDs stop serving it, and `--api-versions storagemigration.k8s.io/v1` to have the `StorageVersionMigration` objects rendered too.

`kubectl apply -k crd/bases/v1alpha1` and `kubectl apply -k crd/bases/v1alpha2` install the CRDs of one version alone. kustomize cannot combine the two into CRDs that serve both.

### Tinkerbell itself

With `--enable-crd-migrations`, Tinkerbell installs the CRDs at startup. It cannot configure the conversion webhook, so each CRD is installed with the version it stores only: Hardware, Workflow and Job are then served as `v1alpha2` alone. This is what the embedded API server uses.

The API server refuses to remove a version that objects are still stored in, so Tinkerbell fails to start this way in a cluster that already holds `v1alpha1` Hardware, Workflows or Jobs. Install the CRDs with the chart there, or as the chart renders them.

## Objects stored as v1alpha1

A CRD that changes the version it stores does not rewrite the objects it already has. A Hardware, Workflow or Job written before the upgrade stays in etcd as `v1alpha1`, and the API server converts it with the webhook each time it is read. Tinkerbell does not rewrite these objects: the conversion is all it needs to work with them. An object is stored as `v1alpha2` the next time anything writes it, which for most is the next time Tinkerbell writes their status.

The cluster rewrites the rest. The chart creates a `StorageVersionMigration` for each of the three resources (`crds.storageVersionMigration`), named `<name>-hardware-v1alpha2`, `<name>-workflows-v1alpha2` and `<name>-jobs-v1alpha2`. For each, kube-controller-manager writes every object once, through the conversion webhook, and then takes `v1alpha1` out of the CRD's `status.storedVersions`. A migration that is created before Tinkerbell serves the webhook, as in the upgrade itself, waits for it. It also works after `v1alpha1` is no longer served.

```bash
kubectl get storageversionmigrations
```

shows how far they are: `Succeeded` once nothing is stored as `v1alpha1` any more. Until then, and in a cluster without the `storagemigration.k8s.io/v1` API, an object that is stored as `v1alpha1` cannot be read, and so cannot be deleted, while the webhook is not there: do not uninstall the release and then delete the CRDs of such a cluster.

The CRD's `status.storedVersions` keeps listing `v1alpha1`, and the API server refuses to remove a version that is listed there. That matters only when `v1alpha1` is to be removed from a CRD, which nothing in Tinkerbell does: [the cleanup](#the-cleanup) stops serving the version and leaves it in the CRD, and objects stored as `v1alpha1` are read as before. To remove the version, every object of the CRD has to be written once and `v1alpha1` taken out of `status.storedVersions`, which the migrations above do, and by hand in a cluster without that API, as Kubernetes describes in [upgrading existing objects to a new stored version](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definition-versioning/#upgrade-existing-objects-to-a-new-stored-version). Managed fields entries written through `v1alpha1` have to go too: a server-side apply to an object that has one fails once the version is gone from the CRD, and Tinkerbell applies the status of Hardware that way. A version that is listed and not served does not have this problem.

## Kinds that were several objects

Two `v1alpha1` kinds kept a part of themselves in objects of another kind, which `v1alpha2` does not have. A Job ran its actions through bmc Tasks, and a Hardware named the bmc `Machine` that held its BMC connection. The API server converts one object at a time, so a conversion cannot move a Task into a Job or a Machine into a Hardware. Rufio does, with a migration controller for each:

**bmc Tasks to Job.** A `v1alpha1` Job controller created one bmc Task per action of a Job, in order, and read how far the Job was from them. A Job now runs its operations itself and records that in `status.completedOperations`. For a Job that still has Tasks, Rufio reads from them the operations that are done, the operation that was performed and is not known to be done, and why the Job failed, writes that to the Job's status, and deletes the Tasks. Until then it does not run the Job, and it never runs the Tasks of a Job. A Job that was in the middle of its operations when Tinkerbell was upgraded goes on where it was, and no operation that a Task recorded is performed twice. A Task recorded an action once the BMC had answered, so an action that was being sent when the old Rufio stopped is sent again, as the old Rufio would have done after a restart. The Tasks of a Job that is gone are deleted.

**A bmc Task on its own to a Job.** A bmc Task that no Job controls was created by a `v1alpha1` client to run one action. Rufio runs it as before. Once it has completed or failed, Rufio creates a `v1alpha2` Job of the Task's name and namespace, with the Task's connection and its action as the Job's operations, writes to the Job's status how and when the Task ended, and then deletes the Task. The Job is the record of the Task and is never run: the annotation `bmc.tinkerbell.org/v1alpha1-task: <UID of the Task>` marks it. A Task created later under the same name replaces that Job when it ends.

**bmc Machine to Hardware.** A Hardware whose `bmcRef` names a Machine gets its `spec.bmc` from the Machine, unless it already has one, and the annotation `bmc.tinkerbell.org/machine: <namespace>/<name>`. Once every Hardware that refers to the Machine holds a connection, Rufio deletes the Machine. The Hardware keeps the connection and the annotation, Rufio checks the BMC for the Hardware from then on, and a `v1alpha1` Job that names the Machine runs against the Hardware. When several Hardware held the Machine's connection, such a Job uses the first of them by name.

A Machine that no Hardware refers to is left alone for a minute after it is created, so that manifests that create a Machine and its Hardware together are not split up. After that Rufio creates a Hardware of the Machine's name and namespace that holds the connection and nothing else, and deletes the Machine.

While a Machine exists, the connection of a Hardware that has the annotation follows it. A Machine that is created again under the name is moved into the Hardware again, overwriting the connection there, and deleted again. Remove the annotation to manage the connection on the Hardware.

Rufio registers what is for bmc Machines and bmc Tasks only when their CRDs are installed, which it finds out when it starts.

## Translated kinds

`Template` and `WorkflowRuleSet` have no `v1alpha2` version: a Task replaces a Template, and a Policy replaces a rule set. The Tink controller translates each one, and neither owns its translation. As with a Hardware and its bmc Machine, an annotation on the translation names what it was translated from:

| Translation | Annotation | Value |
| --- | --- | --- |
| Task | `tinkerbell.org/v1alpha1-template` | The Template's name |
| Policy | `tinkerbell.org/v1alpha1-workflowruleset` | The rule set's name |

- A Template is deleted as soon as all of its Tasks are there, and a rule set as soon as its Policy is. The Tasks and the Policy are then yours to change: nothing follows a source that is gone.
- The Tasks of a Template hold all of it. Besides the Template's name, each carries what the Template said about its task and a Task has no field for (the task's name and place, its worker, the global timeout) in the annotation `tinkerbell.org/v1alpha1-template-task`. A Workflow or rule set that names a Template that is gone uses these Tasks, see [Workflows created through v1alpha1](#workflows-created-through-v1alpha1).
- A Template that is created again under the name is translated again, overwrites the Tasks that follow it, and is deleted again. A Task whose task the Template no longer has is deleted, and so are all Tasks of a Template that stops translating.
- Remove the `tinkerbell.org/v1alpha1-template` annotation to take a Task over, or the `tinkerbell.org/v1alpha1-workflowruleset` annotation to take a Policy over. It is then never changed again. The Tasks of a Template stand for it only together: once one of them is taken over or deleted, a `v1alpha1` Workflow that names the Template no longer renders, and says how many of the Tasks are left.
- A Task or Policy of the name of a translation, without the annotation, is yours and is left as it is. Its Template or rule set is then not replaced, and stays.

A translation made by an earlier version, which was owned by its source, loses the owner reference the next time the Tink controller looks at it.

**Template to Task.** The Tink controller turns a Template into one Task per template task, named `<template>-<task>`. A Template's `data` is templated YAML, so this works only when its structure does not depend on the template and every variable it uses has a `v1alpha2` equivalent. A Template that does not translate stays, annotated `tinkerbell.org/v1alpha2-translation: <reason>`, and `v1alpha1` Workflows keep rendering it.

An `if` translates in the two places a Task has for it. Inside one value (`image: "img:{{ if .debug }}debug{{ else }}latest{{ end }}"`) it stays a template of that field, unless a branch could change the YAML around it, with a quote or a `#` for example. Around whole actions it becomes the `if` field of each of them, with `else` and nested `if`s combined into one condition. An `if` around anything else, such as a task, some fields of an action or an environment variable, does not translate, and neither does `with`.

A `range` does not translate. A Task has a fixed list of actions, each with an `if`, and nothing that repeats an action once for every disk or interface of a Hardware. Such a Template keeps running in `v1alpha1` Workflows as before. To replace it, write the Task yourself, for example with one action whose command loops over the items, and delete the Template.

**WorkflowRuleSet to Policy.** A rule set whose Template translates, and whose tasks all run on the enrolling Agent, becomes a Policy of the same name, and the Tink controller then deletes the rule set. A rule set whose Template was already replaced is translated from the Template's Tasks. Agents are enrolled through the Policy from then on. The Workflows the rule set created stay: the Tink controller removes their owner reference to the rule set before it deletes it.

The rule sets that remain are the ones that could not be replaced. Each is annotated `tinkerbell.org/v1alpha2-translation: <reason>` and keeps enrolling Agents as before:

- Its Template does not translate, or is not there. Change the Template until it translates, or write the Policy and its Tasks yourself and delete the rule set.
- One of its tasks does not run on the enrolling Agent, or its `spec.workflow.namespace` is another namespace.
- A Policy of its name exists without the `tinkerbell.org/v1alpha1-workflowruleset` annotation. That Policy is yours and is not overwritten. Delete the rule set if the Policy already replaces it. To have the rule set's translation replace the Policy instead, delete the Policy or annotate it `tinkerbell.org/v1alpha1-workflowruleset: <rule set name>`.

Two things change when a rule set is replaced:

- **An Agent without a Hardware is no longer enrolled.** A Policy's Workflow targets a Hardware, so a Policy enrolls only an Agent that has one, while a rule set also enrolled an Agent that had none. Before upgrading, enable auto discovery (`--tink-server-auto-discovery-enabled` with `--tink-server-auto-discovery-auto-enrollment-enabled`), which creates the Hardware of an Agent that has none with enrollment enabled, or create the Hardware of those Agents yourself.
- **Manifests that still contain the rule set create it again.** With `kubectl apply`, a Helm chart or a GitOps tool, the rule set comes back, is translated into the Policy that follows it, overwriting what was changed in that Policy, and is deleted again. Remove the rule set from those manifests and keep the Policy there instead.

## Workflows created through v1alpha1

A `v1alpha1` Workflow names a Template (`templateRef`). A `v1alpha2` Workflow's spec cannot change once it is created, so the spec of such a Workflow is not moved onto the Template's Tasks. It runs in compatibility mode: the Tink controller renders the Template for it, as before, and when the Template is gone, the Tasks that replaced it. The Workflow reports the same tasks and actions either way, under the names the Template gave them, on the workers of its `hardwareMap`, with the Template's global timeout. This also holds for a Workflow that a `v1alpha1` client creates after the Template was deleted, and when the `Template` CRD is no longer installed. Workflows created as `v1alpha2` name Tasks (`taskRef`).

The condition that says a Workflow rendered keeps the type `v1alpha1` gave it, `TemplateRenderedSuccess`. Its message says what rendered: `tasks rendered successfully`, or `template rendered successfully` for a Workflow whose Template was rendered.

A `v1alpha1` Workflow named the Agent of each task itself (`hardwareMap`). A `v1alpha2` Workflow that targets a Hardware runs on the Agent in the Hardware's `spec.agent.id`, which a Hardware created as `v1alpha1` does not have. Set it before a `v1alpha2` Workflow targets the Hardware: until then the Workflow does not render (`it has no agentID, and no Hardware with one`), and it renders once the Hardware has one.

## When nothing of v1alpha1 is left

The migration of the kinds that only `v1alpha1` has is over when this lists nothing:

```bash
kubectl get templates.tinkerbell.org,workflowrulesets.tinkerbell.org,machines.bmc.tinkerbell.org,tasks.bmc.tinkerbell.org --all-namespaces
```

An object that is listed was not replaced. It carries the reason in the annotation `tinkerbell.org/v1alpha2-translation`, a Warning event `TranslationFailed` says the same, and the object keeps working as it did in `v1alpha1`. The reasons, and what to do about each:

| Kind | Reason | What to do |
| --- | --- | --- |
| Template | It does not translate: a `range`, a `with`, an `if` around something other than whole actions, or a variable without a `v1alpha2` equivalent | Change the Template until it translates, or write the Tasks yourself and delete the Template |
| Template | A Task of the name one of its Tasks would have exists and was not translated from it | Delete that Task, or annotate it `tinkerbell.org/v1alpha1-template: <template>` to have the translation replace it |
| WorkflowRuleSet | See [Translated kinds](#translated-kinds) | |
| bmc Machine | Its connection has no `v1alpha2` form, see [What does not carry over](#what-does-not-carry-over) | Set the connection in `spec.bmc` of the Hardware and delete the Machine |
| bmc Machine | No Hardware refers to it, and a Hardware of its name exists that does not refer to it | Set the connection in `spec.bmc` of the Hardware it belongs to and delete the Machine |
| bmc Task | Its connection has no `v1alpha2` form, or its action has no `v1alpha2` operation | Delete the Task |
| bmc Task | A Job of its name exists that did not replace it | Delete the Job or the Task |

A bmc Machine without the annotation is waiting: for the minute after it was created, or for a Hardware that refers to it and cannot take its connection. A bmc Task without the annotation is still running, or belongs to a Job.

### The cleanup

Once the list is empty, Tinkerbell takes `v1alpha1` out of the cluster (`--enable-v1alpha1-cleanup`, on by default):

1. It deletes the CRDs of the four kinds, when none of them has had an object for two minutes. A single object that was not replaced keeps all four: Tinkerbell logs `v1alpha1 objects that were not replaced remain: keeping the v1alpha1 CRDs` with the kinds that have one.
2. It then stops serving `v1alpha1` of Hardware, Workflow and Job (`served: false`).

The cluster then has the `v1alpha2` API alone. This lists the five `v1alpha2` CRDs, each serving `v1alpha2` only:

```bash
kubectl get crd -o custom-columns='NAME:.metadata.name,SERVED:.spec.versions[?(@.served==true)].name' | grep tinkerbell.org
```

The command at the top of this section then fails with `the server doesn't have a resource type "templates"`: the kinds are gone.

- **When Tinkerbell starts**, it does both steps before anything else, without the two minutes: kinds that have no object then are not in use. Only CRDs that were installed in the last two minutes are left for the two minutes, because whoever installed them may be about to create objects.
- **Tinkerbell restarts when the CRDs of the four kinds come or go.** It has controllers for the kinds the cluster serves when it starts, so it starts again when one of the four CRDs is deleted or installed, and logs `the v1alpha1 kinds the cluster serves changed: restarting`. The process replaces itself: the Pod and its container stay, and the container's restart count does not rise. Tinkerbell's services are down for the seconds a start takes.
- **`v1alpha1` stays listed in the three CRDs**, not served and not stored. Objects that were written before the upgrade and not since are still stored as `v1alpha1`, see [Objects stored as v1alpha1](#objects-stored-as-v1alpha1). The API server reads them through the conversion webhook, which therefore stays in place.
- **The cleanup needs permission to read and write CRDs**, which the chart grants with `rbac.type: ClusterRole`, and looks at the objects of every namespace. The chart turns it off with `rbac.type: Role`. Without the chart it is off when `--backend-kube-namespace` is set, unless the flag enables it.
- **Restart kube-controller-manager after the cleanup, when it has been running since before the upgrade.** The garbage collector knows each object by the version it first saw it as. For a Hardware, Workflow or Job it first saw as `v1alpha1`, it asks for that version when the object's owner is deleted, and no longer gets it: the object can stay, with an owner reference to an object that is gone, until kube-controller-manager starts again. Whether it does depends on timing, so do not take an object that was collected as a sign that the restart is not needed. This concerns objects that have an owner, as the Workflows and Jobs of a Cluster API provider do. Tinkerbell logs the reminder when it stops serving `v1alpha1`.

To keep `v1alpha1`, set `deployment.envs.globals.enableV1alpha1Cleanup` to `false` (`--enable-v1alpha1-cleanup=false`). Do so while anything still creates `v1alpha1` objects, or reads Hardware, Workflows or Jobs as `v1alpha1`.

**An upgrade of the release leaves the cluster as the cleanup left it.** The chart does not install `v1alpha1` (`crds.v1alpha1`, default `false`), and needs no flags to apply the CRDs Tinkerbell changed: Tinkerbell leaves no field manager of its own on them. With `crds.v1alpha1: true`, each upgrade brings the four CRDs and the served version back, Tinkerbell restarts, and takes them out again two minutes later.

To bring `v1alpha1` back, turn the cleanup off first, and install `v1alpha1` once Tinkerbell runs without it:

```bash
helm upgrade <release> <chart> --namespace <namespace> --reuse-values --set deployment.envs.globals.enableV1alpha1Cleanup=false
kubectl --namespace <namespace> rollout status deployment/<release>
helm upgrade <release> <chart> --namespace <namespace> --reuse-values --set crds.v1alpha1=true
```

Without the cleanup, Hardware, Workflow and Job keep serving `v1alpha1`, and the four CRDs stay. They can still be deleted by hand once the list above is empty: `v1alpha1` Workflows that name a replaced Template and `v1alpha1` Jobs that name a replaced Machine keep working without them.

What changes for whoever still uses `v1alpha1`:

- **After the cleanup, `v1alpha1` is gone for clients.** A `kubectl apply` of a `v1alpha1` manifest fails with `no matches for kind`, and so does a controller that reads or writes Hardware, Workflows or Jobs as `v1alpha1`, or creates bmc Machines or Tasks. Move every client to `v1alpha2` first, or turn the cleanup off.
- **Manifests that still contain a replaced object create it again.** With `kubectl apply`, a Helm chart or a GitOps tool, a Template, rule set or Machine comes back, is translated again, overwriting what was changed in the Tasks, the Policy or the Hardware's connection that follow it, and is deleted again. Remove these objects from the manifests and keep their `v1alpha2` form there instead.
- **A client that reads a replaced object back no longer finds it.** That includes a client that creates a bmc Task and polls it for the outcome: the Task is gone soon after it ends, and the Job of its name says how it ended.
- **A Machine nothing referred to becomes a Hardware.** That Hardware has a BMC connection and nothing else. Whatever selects Hardware, such as a Cluster API provider, sees it: give it labels that keep it out of the selection, or move the connection into the Hardware it belongs to and delete it.
- **Replaced objects are deleted with their dependents.** The Workflows of a rule set are released from it first. Any other object that names a Template, a rule set or a bmc Machine as its owner is garbage collected when that owner is deleted. Nothing in Tinkerbell creates such an object.

## What does not carry over

- **Secrets in another namespace.** A `v1alpha2` BMC connection reads its Secrets from the namespace of the object that holds it. A Machine whose connection names a Secret in another namespace is not moved into a Hardware and is not deleted, its `Contactable` condition turns `False` with the reason, and a Job or bmc Task that uses such a connection fails.
- **The Machine's port.** A `v1alpha1` connection's top-level `port` has no `v1alpha2` field and is not carried over. The ports in the provider options are.
- **Action retries.** `Task.spec.actions[].retries` is part of the API, and Tinkerbell does not act on it yet: an Action runs once.
