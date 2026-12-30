# Reporting a containerd Action result

For each Action attempt, tink-agent bind-mounts an empty, writable file at
`/tink-agent-message`. An Action can write a diagnostic before exiting.

```sh
echo "image verifie" > /tink-agent-message
exit 0
```

A zero exit code marks the Action `SUCCESS`. A nonzero exit code on the final
attempt marks it `FAILED`.

```sh
echo "disk is full" > /tink-agent-message
exit 1
```

The Agent reports the **first 4 KiB (4096 bytes) of the last line** from the final
attempt. It removes the line ending, preserves other whitespace, and stops
before any UTF-8 character that would cross the limit.

An empty file or an empty final line produces the default message, `action completed`.
The Agent logs a read error or invalid UTF-8 and uses the same default.

Each retry gets a fresh file. The Agent removes it after the attempt, including
when it retains a failed container for debugging. If file creation fails, the
Agent logs the error and runs the Action without the mount. Workflow mounts
targeting `/tink-agent-message` or a child of that path are skipped. If an
image contains a directory at that path, mounting the file fails before the
Action starts.

Tink Server stores Action states and messages in `status.tasks[].actions[]`.
**All Action messages in a Workflow share a 256 KiB budget**, measured in UTF-8.
A new report replaces the same Action's previous message.
If the new message would exceed the budget, the server omits it, logs the
omission, and records the state. Other Actions keep their messages.

The matching Task and Action IDs and the reported state appear in
`status.currentState`. The top-level `status.state` tracks the whole Workflow.
This query prints the failing Action's diagnostic for `install-node-01`.

```sh
kubectl get workflow.tinkerbell.org install-node-01 -o json | jq -r '
  .status | select(.currentState.state == "FAILED") | .currentState as $current
  | .tasks[]? | select(.id == $current.taskID)
  | .actions[]? | select(.id == $current.actionID)
  | .message // empty'
```
