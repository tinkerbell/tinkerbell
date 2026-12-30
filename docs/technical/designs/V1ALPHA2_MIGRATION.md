# v1alpha2 Migration

Status: proposed

This is a decision document. It proposes the general path for moving users from
v1alpha1 to v1alpha2, so the community can agree on it before implementation
starts. Implementation details are left to future implemenation design docs that will follow.

## 1. Problem

v1alpha2 changes every Tinkerbell API. Some kinds keep their CRD name but change
their schema (Hardware, Workflow, bmc Job), some are renamed or split (Template,
WorkflowRuleSet), and some are folded into others or removed (bmc Machine, bmc
Task). Existing installations hold v1alpha1 objects that must move to v1alpha2
without losing the data users care about: their Hardware, BMC connections,
Templates, and WorkflowRuleSets.

## 2. Decision

- Starting with the v1alpha2 release, Tinkerbell runs v1alpha2 only. No
  component reads or serves v1alpha1, and there's no option to choose a version.
- Each CRD serves and stores one version. There is no conversion webhook.
- A migration CLI, built from this repository as its own executable, moves users
  from v1alpha1 to v1alpha2. It backs up v1alpha1 objects, converts them, and
  can create the converted objects in the cluster. Conversion also works
  offline.
- Upgrading while Workflows or bmc Jobs are running isn't supported. They're
  backed up, not converted.
- Rolling back is a documented manual procedure (section 8), not a CLI feature.

## 3. Goals

- Move the data users care about (Hardware, BMC connections, Templates, and
  WorkflowRuleSets) to v1alpha2, and report clearly what couldn't be moved.
- Let users review and edit converted objects before they reach the cluster,
  including manifests kept in Git.
- Back up every v1alpha1 object before anything changes.
- Make every destructive step explicit and separate.
- Keep a simple path back to v1alpha1.

## 4. Non-goals

- Running v1alpha1 and v1alpha2 side by side, in one cluster or one release.
- Converting Workflows, bmc Jobs, or bmc Tasks.
- Converting every Template (section 6).
- Automating rollback.

## 5. Kind mapping

| v1alpha1                         | v1alpha2                    | Migration                                  |
|----------------------------------|-----------------------------|--------------------------------------------|
| `tinkerbell.org` Hardware        | `tinkerbell.org` Hardware   | Convert; same CRD name, new schema         |
| `bmc.tinkerbell.org` Machine     | Hardware `spec.bmc`         | Merge into the Hardware that references it |
| `tinkerbell.org` Template        | `tinkerbell.org` Task (1:N) | Best-effort convert                        |
| `tinkerbell.org` WorkflowRuleSet | `tinkerbell.org` Policy     | Best-effort convert                        |
| `tinkerbell.org` Workflow        | `tinkerbell.org` Workflow   | Back up only                               |
| `bmc.tinkerbell.org` Job         | `bmc.tinkerbell.org` Job    | Back up only                               |
| `bmc.tinkerbell.org` Task        | none                        | Back up only                               |

## 6. Migration

### 6.1 Migration CLI

The migration CLI is a separate executable, so the Tinkerbell binary carries no
v1alpha1 code. It does four things, each as its own step:

- **Back up.** Saves every v1alpha1 object as plain YAML that can be applied
  again. Read-only.
- **Convert.** Turns v1alpha1 YAML into v1alpha2 YAML and reports what it
  couldn't convert, and why. It needs no cluster, so it works on a backup or
  on manifests kept in Git.
- **Remove v1alpha1.** Removes the v1alpha1 CRDs and their objects. This is the
  only step that deletes anything, and it runs only when asked. Hardware,
  Workflow, and bmc Job keep their CRD names in v1alpha2, so their v1alpha1 CRDs
  must be gone before v1alpha2 objects can be created.
- **Apply.** Creates the v1alpha2 CRDs, if they're missing, and the converted
  v1alpha2 objects. It never deletes or overwrites anything.

Users can review and edit the converted YAML between steps.

The CLI refuses to change the cluster while Tinkerbell is running, and refuses
to use a backup that no longer matches the cluster.

### 6.2 What converts

- **Hardware** converts to v1alpha2 Hardware.
- **Machine** is merged into the `spec.bmc` of the Hardware that references it.
  A Machine that no Hardware references becomes a Hardware with only
  `spec.bmc`. A Machine whose credentials are in another namespace isn't
  converted, because v1alpha2 doesn't allow cross-namespace references.
- **Template** becomes one Task per Template task. A v1alpha1 Template is one
  templated string, so templating can appear anywhere, even where it changes the
  YAML structure. A v1alpha2 Task is fully typed and allows templating only in
  specific fields. A Template converts only when all of its templating fits
  inside those fields. Otherwise it's reported for the user to rewrite.
- **WorkflowRuleSet** becomes a Policy, if its Template converts.
- **Workflow, bmc Job, and bmc Task** are backed up only. They're short-lived
  and finished by the time of the upgrade.

Converted objects keep their names, namespaces, labels, and annotations. Status
isn't carried over.

## 7. Upgrade procedure

1. Pause anything that creates v1alpha1 objects, such as GitOps tools or
   Cluster API Provider Tinkerbell, and move its sources to v1alpha2.
2. Let running Workflows and bmc Jobs finish.
3. Stop Tinkerbell.
4. Back up and convert. Review the report and fix anything that didn't convert.
5. Remove v1alpha1.
6. Apply the converted objects.
7. Deploy the v1alpha2 release of Tinkerbell.

## 8. Rollback procedure

Rollback restores the v1alpha1 backup taken during the upgrade. Changes made
after the upgrade, and objects created in v1alpha2, are lost.

1. Stop Tinkerbell.
2. Remove the v1alpha2 CRDs. This deletes all v1alpha2 objects.
3. Deploy the previous v1alpha1 release of Tinkerbell. It installs the v1alpha1
   CRDs.
4. Apply the backed-up Hardware, Machines, Templates, and WorkflowRuleSets.

Don't restore Workflows or bmc Jobs. Their status isn't restored, so Tinkerbell
would run them again.

## 9. Changes to Tinkerbell

- Every component moves to v1alpha2 and drops v1alpha1.
- Tinkerbell refuses to start if the cluster still has v1alpha1 data, and points
  the user to the migration CLI. It never overwrites v1alpha1 CRDs.
- Each generated CRD serves only one version.

## 10. Alternatives considered

### 10.1 Conversion webhook

Hardware, Workflow, and bmc Job could serve both versions from one CRD, with a
conversion webhook translating between them. That lets both versions coexist,
so users could keep their v1alpha1 clients and manifests while they move, which
is a better experience.

It was not chosen because:

- It doesn't cover the migrations that matter most. A webhook converts one
  object at a time, so it can't merge a Machine into a Hardware or split a
  Template into Tasks. A separate migration is needed either way.
- It's a lasting cost for users and maintainers: an HTTPS endpoint the API
  server must reach, TLS certificates (in practice, cert-manager), extra CRD
  configuration, and failed reads of every converted kind whenever the webhook
  is down.
- Converting both ways without losing data means preserving, for as long as
  v1alpha1 is served, every field one version can't represent.
- A significant amount of non-trivial operation code would be required to implement and maintain such a webhook, for limited benefit.

### 10.2 Serving both versions without conversion

A CRD can serve two versions without a webhook, but then only `apiVersion`
changes. Because the schemas differ, objects come back incomplete or wrong in
the other version.

### 10.3 Migrating automatically at startup

Tinkerbell could convert v1alpha1 objects when it starts. But some conversions
need a person to review them, migration deletes data, and the runtime would
have to keep v1alpha1 code.
