# Agent authentication with WireGuard

Status: proposed

API version: v1alpha2. This design uses only v1alpha2 Hardware, Workflow, Task,
and Policy objects.

## Summary

The Tink Agent reaches the Tink Server only through two WireGuard tunnels that
Tinkerbell runs in userspace. A **bootstrap tunnel** accepts any Agent key but
reaches only one RPC, `Register`. `Register` authenticates the Agent against the
credential its Workflow recorded for it: a WireGuard key or a TPM that an
operator pinned on the Agent's Hardware, a WireGuard key pinned for a Workflow
Agent in the Workflow itself, or the first WireGuard key to register while the
Workflow has work for the Agent. When the Workflow has work for the Agent now,
`Register` grants a **session**: a WireGuard key that the server issues for that
one Agent in that one Workflow, which reaches the Workflow service through a
second **session tunnel** and stops working when the Agent's work in the
Workflow ends. One flag turns it on.

Contents:

- [Problem](#problem), [goals](#goals), and [non-goals](#non-goals)
- [Terms](#terms) and [overview](#overview)
- [Design](#design): identity, credentials, tunnels, `Register`, sessions,
  recovery, keys, and enabling
- [Auto discovery and enrollment](#auto-discovery-and-enrollment)
- [Security](#security), [dependencies](#dependencies),
  [operations](#operations), and [verification](#verification)
- [Alternatives considered](#alternatives-considered) and
  [future work](#future-work)

## Problem

Nothing authenticates the Tink Agent to the Tink Server.

- The Agent names itself. Every `GetAction` and `ReportActionStatus` carries an
  `AgentId`, which comes from `worker_id` on the kernel command line. The server
  believes it ([grpc.go](../../../tink/server/internal/grpc/grpc.go)). Anyone who
  can reach the gRPC port can pose as any Agent: they can fetch its Actions,
  including any secrets in Action environment variables, and report false results.
- TLS is optional, and when it's on it never identifies the Agent: there are no
  client certificates. It can also skip server certificate verification
  (`--tinkerbell-insecure-tls`). Without TLS, Actions and their secrets cross
  the network in plaintext.
- Auto discovery and auto enrollment create Hardware and Workflows for whatever
  `AgentId` asks, so a caller can also create objects.

## Goals

1. **Authenticate the Agent cryptographically,** then authorize each request
   against the Agent's identity, its Workflow, and that Workflow's current
   Workflow Task.
2. **An Agent's access to a Workflow ends when the Workflow has no more work for
   it.** The key that grants the access is issued for that Workflow only, can't
   be renewed or used for another Workflow, and stops working when the Agent's
   last Workflow Task in the Workflow ends, the Workflow ends, or its deadline
   passes.
3. **Encrypt all Agent traffic up to the Tinkerbell process.** WireGuard
   encrypts it, and the tunnels end in Tinkerbell's own userspace network
   stack, so no ingress, gateway, or load balancer can read it. gRPC inside the
   tunnels doesn't need TLS, but it is supported there, terminated by
   Tinkerbell.
4. **No privileged WireGuard networking:** no kernel module, no host network
   interface, and no host network changes on the Agent or the server.
5. **Report rejected attempts** to claim an Agent's identity, and give operators
   a way to respond.
6. **Support three credentials,** none needing a human step per boot or per
   Workflow:
   1. **TPM:** the machine's TPM, pinned on its Hardware.
   2. **Pinned WireGuard key:** set once on the Hardware, or in the Workflow for
      a Workflow Agent.
   3. **First-registered WireGuard key:** for machines with neither 1 nor 2. In each Workflow, the first key to register with a matching Agent ID while the
      Workflow has work for the Agent is bound until that Workflow ends.
7. **Leave room for SPIFFE identities.**
8. **Turn it on with one flag.**

## Non-goals

- v1alpha1 objects, including Templates and WorkflowRuleSets.
- Smee's boot path (DHCP, TFTP, iPXE, ISO). Firmware can't run WireGuard.
- mTLS, certificate authorities, certificates to issue or expire, a new external
  service, new configuration objects, and new access to Kubernetes Secrets.
- Agent syslog. It stays plain UDP, attributed by source IP, as today.
- Tootles. Its clients are in the installed OS (cloud-init), which has no tunnel,
  so it keeps its plain listener and source IP lookup.
- The UI and the embedded Kubernetes API, which keep Kubernetes authentication
  and RBAC.
- The NATS and file transports.
- HookOS, which is deprecated. CaptainOS is the only OSIE this design targets.
- Continuing a Workflow on a new first-registered key automatically (see
  [Restarts, key changes, and rebind](#restarts-key-changes-and-rebind)).
- Proving the attributes an Agent reports (see
  [Auto discovery and enrollment](#auto-discovery-and-enrollment)).
- Attestation: proving what software runs on a machine, or that its hardware is
  genuine. [TPM authentication](#tpm) proves which TPM answered, not the
  machine's boot state. Measured boot, PCR policies, and EK certificate
  validation are out of scope; `spec.agent.attestation` is reserved for them
  (see [Future work](#future-work)).

## Terms

| Term | Meaning |
|---|---|
| Agent | The Tink Agent process on a machine. It names itself with an Agent ID. |
| Hardware Agent | An Agent whose identity is a Hardware object: `spec.agent.id` is its Agent ID and `spec.agent.authentication` its credential. A Workflow Task runs on it through `target.hardwareRef`. |
| Workflow Agent | An Agent defined only inside one Workflow, in `spec.agents`, for Agents without Hardware, such as an administrative Agent that configures a switch. Its WireGuard key is always pinned. A Workflow Task runs on it through `target.agentID`. |
| Operator | Whoever deploys Tinkerbell, provides its keys, and writes its Hardware and Workflows. Kubernetes RBAC decides who that is. |
| Device | A userspace WireGuard instance that Tinkerbell starts and manages. It has one private key, one UDP port per address family, and its own network stack; the Tink Server serves gRPC inside it. |
| Peer | A remote WireGuard public key that a device accepts, with the one tunnel address it may use. |
| Bootstrap tunnel | The tunnel through which any Agent reaches `Register`, using its own key. |
| Session tunnel | The tunnel through which an Agent with a session, and a session key, reaches the Workflow gRPC service. |
| Credential | What an Agent authenticates with. Its **type** says what identifies the Agent (a WireGuard key or a TPM), and its **trust** says why it is accepted (pinned or first-registered). |
| Pinned | Set ahead of time by an operator. |
| First-registered | Accepted because it was the first to register while the Workflow had work for the Agent. |
| Binding | The record, in one Workflow, that a first-registered key is the Agent. It is created at the Agent's first session grant in that Workflow and ends with the Workflow. It is part of authentication. |
| Session | A WireGuard key pair the server issues so that one Agent can make requests for one Workflow. It is the result of authorization. |
| ULA | IPv6 Unique Local Address (`fd00::/8`, [RFC 4193](https://www.rfc-editor.org/rfc/rfc4193)): private addresses that are never routed on the internet (FOLLOW-UP: or outside of the WireGuard tunnels?). |

## Overview

### Bootstrap and session tunnels

An Agent has to reach the server before the server knows who it is, yet the
Workflow service must be reachable only by an Agent that is authenticated and
has work to do. One tunnel can't be both open to everyone and closed to
everyone but authorized Agents, so there are two, each served by its own
[device](#terms):

- **The bootstrap tunnel is the front door.** It accepts a handshake from any
  WireGuard key, so every Agent can connect, but the only thing it reaches is
  `Register`. The Agent connects with its own key, its bootstrap key, which it
  generates every boot or has pinned.
- **The session tunnel is the work door.** It accepts only keys that `Register`
  issued, and it reaches `GetAction` and `ReportActionStatus`. Each session key
  belongs to one Agent in one Workflow, and the server stops accepting it when
  that Agent's work in the Workflow ends.

Two devices instead of one with a check in front of the Workflow service keep
unauthenticated keys away from the Workflow service even if a request check has
a bug, and keep a flood of bootstrap handshakes off the device that running
Workflows use (see [Alternatives considered](#alternatives-considered)).

| | Bootstrap tunnel | Session tunnel |
|---|---|---|
| Reaches | `Register` | `GetAction`, `ReportActionStatus` |
| Accepts | Any public key, for a short, fixed time | Only keys of active sessions |
| The Agent's key | The Agent's own: generated every boot, or pinned. The private key never leaves the machine. | Generated by the server for one Agent in one Workflow. The private key is returned once, over the bootstrap tunnel, and not stored. |
| What the server keeps | Nothing durable: the peer lives in memory for seconds | The session public key, in the Workflow's status |
| Lifetime | A connection lasts seconds; the key lasts one boot, or as long as it is pinned | Until the Agent's work in the Workflow ends, times out, etc. |
| Tied to the Agent by | Its [credential](#credentials): a pinned key, a pinned TPM that vouches for the key, or a first-registered binding | The Agent's entry in the Workflow's status |

Figure 1 follows one Agent from boot to its Workflow Tasks and back. The left
column is what the Agent does; the arrows show what crosses the network and
what the server checks at each step. Nothing the Agent learns at boot is
secret.

```text
  Smee (iPXE script or ISO kernel command line)
    │  all public: bootstrap server public key, UDP endpoint, tunnel prefix
    ▼
  Agent ── loads or generates its bootstrap key pair
    │        private key: never leaves the machine
    │        public key:  what the server sees, binds, or matches
    │        TPM, if any: EK and attestation key, sent as evidence
    │
    │  UDP, WireGuard: bootstrap tunnel
    │  (the handshake proves the Agent holds its private key)
    ▼
  Register(agent_id, evidence) ──► Does a Workflow have work for this Agent now?
    │      └──► Does the caller match the credential that Workflow recorded for
    │           the Agent: a pinned key, a TPM (CHALLENGE, answered on the next
    │           poll), a bound key, or no key bound yet? If so: a session.
    │
    │  ◄── session private key, pre-shared key, session server public key
    │        (the server generates the session key pair, returns the private
    │         key once, and keeps only the public key in Workflow status)
    │
    │  UDP, WireGuard: session tunnel
    │  (accepts only keys of active sessions)
    ▼
  GetAction / ReportActionStatus
    │  checked per request: source address → session key → session →
    │  Workflow, Agent, current Workflow Task
    ▼
  Agent's work done ──► session key removed from the session device,
                         Agent drops the session private key, back to Register
```

*Figure 1: an Agent's path from boot to its Workflow Tasks.*

### Authentication and authorization

**How a tunnel proves a key.** This is how WireGuard works, not something
Tinkerbell implements, but the rest of the design relies on it. WireGuard ties
each peer's public key to the tunnel addresses that peer may use, which
WireGuard calls cryptokey routing. Tinkerbell gives each Agent key exactly one
address, derived from the key. Only the holder of the matching private key can
complete a handshake as that key, and WireGuard drops any packet from that key
with another source address. So the source address of a request inside a
tunnel tells the server which key sent it. Tinkerbell never gives one address
to two keys (see [Bootstrap tunnel](#bootstrap-tunnel)).

**Three separate checks.**

1. **Authentication: which Agent is this?** `Register` checks the caller's
   bootstrap key and, for a TPM, its answer to a challenge, against the
   credential a Workflow recorded for the Agent (see
   [Agent identity](#agent-identity)).
2. **Authorization: may this Agent work on this Workflow now?** `Register`
   decides from the Workflow's current Workflow Task, its state, and its
   deadline. A yes is a session (see [Sessions](#sessions)).
3. **Request authorization: may this request go ahead?** Each `GetAction` and
   `ReportActionStatus` is checked against its session, the Workflow's current
   Workflow Task, and the Action the Agent was given (see
   [Request authorization](#request-authorization)).

**Callers are matched only through Workflows.** A Workflow records each of its
Agents' credentials when it is initialized, and `Register` finds the caller
through indexes over those records. It never searches Hardware to
authenticate, so its cost doesn't grow with the number of Hardware objects, and
editing Hardware can't change who a running Workflow trusts. Hardware is read
directly only to record credentials when a Workflow is initialized, and by
[auto discovery and enrollment](#auto-discovery-and-enrollment).

One coupling between authentication and authorization is deliberate: a
[binding](#first-registered-bindings) can only be created while a Workflow has
work for the Agent, and it lives in that Workflow's status. An idle Agent holds
nothing: no binding, no session, and no lease to renew or expire, so an
attacker has nothing to take ahead of time.

### Trust boundaries

- **The provisioning network is hostile.** Anyone on it can reach the bootstrap
  tunnel; nothing there is trusted until `Register` authenticates it.
- **The boot path is the trust anchor for the bootstrap server key.** The key
  arrives in the same iPXE script or ISO as the kernel and initramfs, so it is
  exactly as trustworthy as they are. Whatever protects the boot path, such as
  iPXE fetching its script over verified HTTPS, protects the key too.
- **Operators are trusted** through what they write: Hardware
  `spec.agent.authentication`, Workflow `spec.agents`, the rebind annotation,
  and the server key files.
- **The Agent's machine is one trust domain.** Anything with root on it,
  including Actions, has the Agent's access.

| Policy | Accepts | Main risk |
|---|---|---|
| `disabled` (default) | Everything, without authentication, as today | Anyone can pose as any Agent |
| `first-registered` | Pinned and first-registered credentials | For an Agent without a pinned credential, whoever registers first after a Workflow has work for it gets the session |
| `pinned` | Only pinned credentials | Needs a TPM or a key on persistent storage for every Agent |

See [Authentication policy](#authentication-policy) and
[Enabling and rollback](#enabling-and-rollback).

## Design

The design starts with who an Agent is and how it proves it
([Agent identity](#agent-identity), [credentials](#credentials)). Then come the
transport ([server devices](#server-devices),
[bootstrap tunnel](#bootstrap-tunnel)), the one RPC that authenticates and
authorizes ([`Register`](#register), [bindings](#first-registered-bindings),
[policy](#authentication-policy)), what authorization grants
([sessions](#sessions), [request authorization](#request-authorization)), how
things recover ([restarts and rebind](#restarts-key-changes-and-rebind),
[refusals](#refusals-and-visibility), [Agent lifecycle](#agent-lifecycle)), and
how it is operated ([server keys](#server-keys), [key rotation](#key-rotation),
[enabling and rollback](#enabling-and-rollback), [API changes](#api-changes)).

### Agent identity

An Agent's identity is the place where its Agent ID and credential are
declared. v1alpha2 has two:

- **Hardware Agents.** A Hardware's `spec.agent.id` is the ID of the Agent that
  runs on it, and `spec.agent.authentication` is how that Agent proves itself
  (see [Credentials](#credentials)). A Workflow Task runs on it by naming the
  Hardware in `target.hardwareRef`.
- **Workflow Agents.** A Workflow's `spec.agents` defines Agents that exist only
  for that Workflow, for Agents without Hardware, such as an administrative
  Agent that configures a switch or IPAM, for example. Each has an `id` and a required
  WireGuard public key, so a Workflow Agent's credential is always a pinned
  WireGuard key. A Workflow Task runs on it by naming it in `target.agentID`.

```yaml
kind: Workflow
metadata:
  name: rack-12
spec:
  agents:
    - id: switch-setup
      authentication:
        wireguard:
          publicKey: <the Agent's bootstrap public key, base64>
  tasks:
    - name: "configure switch"
      target:
        agentID: switch-setup        # a Workflow Agent
      taskRef:
        name: "configure switch"
    - name: install
      target:
        hardwareRef:
          name: machine1            # a Hardware Agent
      taskRef:
        name: "install os"
```

**A Workflow records its Agents' credentials once.** When the Tink Controller
initializes a Workflow, before any Workflow Task can wait for an Agent, it adds
one entry to `status.agents` for each distinct target: the Agent ID, and a
snapshot of the credential, read from the Hardware for a `hardwareRef` target
or from `spec.agents` for an `agentID` target. `Register` authenticates callers
against these entries only.

```yaml
status:
  agents:
    - target:
        hardwareRef:
          name: machine-1              # or agentID: switch-setup
      agentID: 3c:ec:ef:4c:4f:54       # the ID the Agent registers with
      credential:                      # recorded when the Workflow is initialized
        trust: Pinned                  # Pinned or FirstRegistered
        tpm:                           # set for a TPM credential
          ekPublicKeyHash: <hex>
        wireguard:                     # set for a pinned key, or once a first-registered key binds
          publicKey: <base64>
        sourceAddresses:               # for the optional source check
          - 192.0.2.10
      session: {}                      # see Sessions
```

- **The initialization snapshot data is never refreshed automatically.** Editing a Hardware's `spec.agent`
  affects only Workflows initialized afterwards. To change the key a running
  Workflow trusts, an operator rebinds it (see
  [Restarts, key changes, and rebind](#restarts-key-changes-and-rebind)). A
  Workflow's spec can't change after it is created, so the same holds for
  Workflow Agents. User documentation must say so.
- **A `hardwareRef` target whose Hardware has no `spec.agent.id` fails the
  Workflow at initialization,** with its `Succeeded` condition `False` and
  reason `AgentUndefined`. No Agent could ever register for it, so waiting
  would only hide the mistake until the Workflow's timeout.
- **Hardware is read only to take the initialization snapshot,** and by
  [auto discovery and enrollment](#auto-discovery-and-enrollment). `Register`
  never reads Hardware to authenticate.
- **Nothing crosses a namespace.** A Workflow's `hardwareRef` names Hardware in
  its own namespace, so its snapshot is too.
- **Whoever can write Hardware decides how its Agent proves itself in new
  Workflows. Whoever can write Workflows decides what Agents run, and, through
  `spec.agents`, which keys a Workflow trusts.** Creating a Workflow with a
  Workflow Agent declares an identity, so write access to Workflows must be
  granted with that in mind.
- **An Agent ID can appear in several places:** in a Hardware, and as a
  Workflow Agent in other Workflows. Each entry authenticates by its own
  credential.

### Credentials

A credential is what an Agent authenticates with. Two things describe it:

- **Type: what identifies the Agent.**
  - **WireGuard:** its WireGuard bootstrap key, which the tunnel handshake
    proves.
  - **TPM:** its TPM's endorsement key (EK), which vouches for each boot's
    WireGuard key through a challenge in `Register`.
- **Trust: why it is accepted.**
  - **Pinned:** only a credential an operator set ahead of time.
  - **First-registered:** the first key to register while a Workflow has work
    for the Agent is accepted and bound for that Workflow (see
    [First-registered bindings](#first-registered-bindings)).

Every Agent presents a WireGuard key, because every Agent comes through the
bootstrap tunnel; a TPM vouches for that key rather than replacing it.

| Type | Trust | Set in | The Agent proves | Its WireGuard key | For |
|---|---|---|---|---|---|
| WireGuard | First-registered | Nothing to set | That it holds the key; the first key to register is bound | New every boot | Machines without a TPM or persistent storage |
| WireGuard | Pinned | Hardware `spec.agent.authentication.wireguard.publicKey`, or Workflow `spec.agents[].authentication.wireguard.publicKey` | That it holds that key, through the tunnel handshake | The same key every boot | Agents with persistent storage, and every Workflow Agent |
| TPM | Pinned | Hardware `spec.agent.authentication.tpm.ekPublicKeyHash` | That its TPM holds the EK, through a challenge in `Register` | New every boot | Machines with a TPM |

On Hardware, the field names the type, and a value makes it pinned:

```yaml
spec:
  agent:
    id: 3c:ec:ef:4c:4f:54
    authentication:
      tpm:
        ekPublicKeyHash: <SHA-256, lowercase hex>    # TPM, pinned
    # wireguard:
    #   publicKey: <bootstrap public key, base64>    # WireGuard, pinned
    # wireguard: {}                                  # WireGuard, first-registered
```

- At most one type is set. Without `spec.agent.authentication`, or with an
  empty `wireguard`, the Agent's WireGuard key is first-registered. A `tpm`
  without a hash is invalid. (These are [API changes](#api-changes).)
- A pinned credential removes the first-registered race: only the pinned key,
  or a key the pinned TPM vouches for, is accepted.
- A pinned credential lets a Workflow continue after a reboot (see
  [Restarts, key changes, and rebind](#restarts-key-changes-and-rebind)).
- The `pinned` [policy](#authentication-policy) requires a pinned credential
  for every Agent.
- A TPM trusted on first use isn't supported (see [Future work](#future-work)).

The type names, in lower case, are also the Hardware fields and, for a TPM, the
`Register` evidence type. A future SPIFFE type fits the same way.

#### Pinned WireGuard key

The Agent loads its bootstrap key from a key file, and only that key is
accepted. The key file must survive reboots: an Agent that isn't on CaptainOS,
such as an administrative Agent, keeps it on a mounted Secret or volume. A key
in `/run` lasts only one boot, so pinning it works only until the next reboot.

The Agent logs its public key at startup, so that an operator can copy it into
the Hardware or Workflow to pin it, or into a rebind annotation, and find it in
the server's logs. Logging the key establishes no trust; only an operator
writing it does.

Pinning a key records the operator's trust in it. Nothing proves where the key
is kept. On a machine with a TPM, a TPM is the better credential: it needs no
key stored on the machine.

#### TPM

Every TPM 2.0 has an endorsement key (EK), created from a seed fixed at
manufacture. Its private key never leaves the TPM, and it survives TPM clears,
disk wipes, and reinstalls. It can't sign; it can only decrypt, in a protocol
called credential activation. With a TPM, the Agent proves that its TPM holds
the pinned EK, and its WireGuard key stays a fresh key every boot. Nothing is
stored on the machine.

**The pinned value** is the EK public key's hash: SHA-256 of its PKIX
(SubjectPublicKeyInfo) DER encoding, in lowercase hex. That is the value
spire-tpm-plugin pins as `tpm:pub_hash`, so one inventory value serves both.
The Agent uses the RSA 2048 EK from the TCG default template, the one TPMs ship
certificates for, and logs its hash at startup.

**The protocol**, carried by [`Register`](#register):

1. At startup the Agent opens the TPM, creates the EK and an attestation key
   (AK), and logs the EK hash. The AK is a restricted signing key that can't
   leave the TPM. On every `Register` it sends `tpm` evidence: the EK public
   key, the EK certificate if the TPM has one, and the AK's public area.
2. When the Agent's entry has a TPM credential and there is something to grant,
   the server hashes the EK public key and compares it with the pinned hash. On
   a match it checks the AK's attributes, then runs `TPM2_MakeCredential` in
   software: a random secret, encrypted so that only a TPM that holds this EK,
   and has an object with the AK's name loaded, can recover it. It returns
   `CHALLENGE` with the result and a ticket.
3. The Agent recovers the secret with `TPM2_ActivateCredential`. In its next
   `Register` it sends, with the ticket, HMAC-SHA256 keyed by the secret over
   the bootstrap server public key it is connected to and its own bootstrap
   public key. It never sends the secret.
4. The server computes the same MAC with the secret from the ticket, its own
   bootstrap public key, and the caller's key, and compares. The caller is
   authenticated, and the grant goes ahead as for a pinned key.

**What binds the WireGuard key to the TPM is the tunnel.** The challenge and its
answer travel through the bootstrap tunnel of the key that asked, and the ticket
names that key. So the TPM vouches for that boot's key without signing it.
Answering a challenge for a key it doesn't hold would take the real TPM, which
means running code on that machine.

**The answer names the server the Agent sees.** Without that, an attacker posing
as the server could register with the real server for the Agent, pass the
challenge it gets to the real Agent, and return the Agent's answer as its own.
With the MAC, the relayed answer names the attacker's server key, not the real
one, and doesn't match.

- A reboot brings a new WireGuard key but the same EK, so a Workflow continues
  after a reboot on the new key.
- No key is stored on the machine: nothing to seal, to copy off the disk, or to
  rotate.
- EK certificates aren't validated against TPM manufacturer CAs. The pinned hash
  already names one TPM, and a valid certificate alone proves only that a TPM is
  genuine, not which machine it is in. The Agent sends the certificate so that
  validation can be added.
- Where EK hashes come from is the operator's choice: the Agent's startup log,
  tpm2-tools on the machine, purchase or inventory records, or OEM platform
  certificates, which bind the TPM to the server's serial number.
- Clearing the TPM doesn't change the EK. Replacing the TPM or the motherboard
  does, and needs a new hash.
- An Agent without a TPM, or with its TPM use turned off, sends no evidence.
  Evidence from an Agent whose credential isn't a TPM is ignored.
- TPM authentication proves which TPM answered, not what software asked.
  Anything with root on the machine can use its TPM, including Actions.

#### Authentication, not attestation

A TPM credential uses a TPM attestation mechanism, but what it establishes is
authentication. The two answer different questions:

- **Authentication: who is this?** "This caller is the Agent whose TPM holds EK
  X." Its result is a verified credential. A TPM answers this, as a WireGuard
  key does.
- **Attestation: what is it, and what state is it in?** In the IETF RATS
  architecture ([RFC 9334](https://www.rfc-editor.org/rfc/rfc9334)), an
  attester produces evidence about its state and a verifier appraises it
  against reference values: measured boot (PCR quotes), firmware versions, a
  genuine TPM (its EK certificate chain), or as-built components (OEM platform
  certificates). This design does none of that.

The vocabulary overlaps. Inside the challenge, credential activation proves that
the attestation key lives in the same TPM as the EK, which TCG calls key
attestation; that is the mechanism, not the result. SPIRE calls all of its join
methods node attestation, including join tokens; Keylime calls the EK and
attestation key step registration, and keeps attestation for quotes. This
design names things by what they establish, so the TPM's EK is pinned under
`spec.agent.authentication`, and `spec.agent.attestation` is kept for
appraisal.

### Server devices

Tinkerbell runs a WireGuard service that starts and manages the two
[devices](#terms), and the Tink Server serves gRPC inside them. The service is
shared infrastructure of the `tinkerbell` binary rather than part of one
component, because devices must be configured from the same flags and keys
that Smee advertises.

- **Two devices, bootstrap and session,** each with its own private key and UDP
  port, because a WireGuard device has exactly one private key.
- **They listen like Tinkerbell's other services:** only in the address
  families `--listener-families` serves (IPv4 by default), each on its own bind
  address and port. IPv4 and IPv6 can use the same port number, because the
  server opens each IPv6 socket as IPv6-only (`IPV6_V6ONLY`), so the two
  families never share a socket. Boot parameters for each family advertise that
  family's endpoint, and `Register` returns the session endpoint in the family
  the Agent connected over.
- **The operator provides the keys and the tunnel prefix** (see
  [Server keys](#server-keys)).
- **One random [ULA](#terms) `/48` holds both tunnels.** The bootstrap tunnel
  uses its first `/64` and the session tunnel the second; the server is `::1`
  in each, such as `fdxx:xxxx:xxxx:0::1` and `fdxx:xxxx:xxxx:1::1`. The prefix
  exists only inside the userspace network stacks of Tinkerbell and the Agent,
  so it can't conflict with host or provisioning networks.

| Service | Bootstrap device | Session device |
|---|---|---|
| gRPC `:42113` | `AgentService` (`Register`) | `WorkflowService` (`GetAction`, `ReportActionStatus`) |

- **TLS inside the tunnels is supported when Tinkerbell terminates it.** The
  tunnels end inside the Tinkerbell process, so no proxy or load balancer can
  terminate TLS for gRPC in them.
- **Each tunnel listener marks its connections** with the tunnel they came
  through, so [request authorization](#request-authorization) knows which
  tunnel a request used.
- **Post-quantum handshake, always on.** Both devices, and the Agent, use
  WireGuard's hybrid post-quantum handshake, which protects recorded traffic
  against a future quantum computer. It is built into Tinkerbell and the Agent:
  there is no setting for it and no fallback to the classic handshake.

### Bootstrap tunnel

The bootstrap tunnel lets any Agent reach `Register` before the server knows
who it is. It is the only path into Tinkerbell for an Agent without a session,
and it reaches nothing else. This section covers what the Agent learns at boot,
the key it connects with, how it polls, and how the server admits and forgets
bootstrap peers.

#### What the Agent learns at boot

When the [authentication policy](#authentication-policy) isn't `disabled`, Smee
writes three public values to the kernel command line, the same way it writes
`grpc_authority` today:

| Kernel parameter | Value |
|---|---|
| `tinkerbell_wg_public_key` | The bootstrap server public key, base64 |
| `tinkerbell_wg_endpoint` | The bootstrap device's UDP `ip:port` |
| `tinkerbell_wg_prefix` | The tunnel `/48` |

None of them is secret. The Agent reads them from `/proc/cmdline` itself; an
Agent flag can override each one. Reading the kernel command line directly is
new: today CaptainOS's `tink-agent-setup` passes the Agent only the parameters
it knows. Because the Agent reads its own parameters, this design needs no
CaptainOS change or release, and the Agent image can gain settings without a
new CaptainOS build.

When the parameters are present the Agent ignores `grpc_authority` and uses only
the tunnels; it never falls back to plain gRPC (see
[Enabling and rollback](#enabling-and-rollback)). The boot parameters are the
only way an Agent learns the bootstrap server key, apart from an authenticated
redirect during [key rotation](#key-rotation).

#### The Agent's bootstrap key

- The Agent loads its bootstrap private key from its key file. If the file
  doesn't exist, it generates an X25519 key and writes it there, readable only
  by the Agent. The private key never leaves the machine.
- The key file defaults to a path under `/run`. CaptainOS runs the Agent on the
  host, where `/run` is a tmpfs, so the key survives an Agent restart but not a
  reboot: each boot gets a new key. An Agent with a
  [pinned WireGuard key](#pinned-wireguard-key) keeps it on persistent storage;
  a TPM Agent doesn't need to, because its TPM identifies it.
- The Agent logs its public key at startup (see
  [Pinned WireGuard key](#pinned-wireguard-key) for why).
- Its bootstrap address is `bootstrap prefix || first 64 bits of SHA-256(public
  key)`. Both sides compute it, so there is no address allocation state.

#### Connecting and polling

An idle Agent polls: it calls `Register` through the bootstrap tunnel every few
seconds until it is granted a session.

- The Agent keeps one bootstrap device, and so one UDP source port, for the
  life of the process, because the server fixes each bootstrap peer to the UDP
  source it first saw (below).
- Before each poll, the Agent removes the server from its device and adds it
  again, so that every poll starts with a fresh handshake. The server forgets
  bootstrap peers after seconds, and without a fresh handshake the Agent would
  send its request to a peer the server no longer has.

#### Admitting bootstrap peers

When a handshake arrives from a key the bootstrap device doesn't know, the
device asks Tinkerbell whether to accept it, and Tinkerbell admits it as a peer
with only its derived address and records `address → key` for
[request authorization](#request-authorization).

- **Every key is admitted.** Anyone with the server's public key, which is
  public, can start a handshake, and keys are free. Deciding who a key is
  belongs to [`Register`](#register). A TPM Agent's key is new every boot, so
  even under the `pinned` policy the device can't know which keys to expect.
- **One address never maps to two keys.** If a new key's derived address
  already belongs to another peer, the new key is refused and counted; the
  existing mapping is never overwritten. Colliding with a given key's 64-bit
  address would take about 2⁶⁴ key generations.
- **The decision uses only memory,** because it runs while WireGuard processes
  the handshake.
- **Each peer is fixed to the UDP source of its first handshake.** The
  WireGuard library doesn't learn a peer's address from its packets, so
  Tinkerbell records it at admission. When a handshake for an existing
  bootstrap peer arrives from another source, after an Agent restart or a NAT
  rebinding, the server removes the peer so that the Agent's next handshake
  retry is admitted at its new source. That handshake isn't verified first, so
  a replayed one can cost a real Agent one retry.
- **Capacity is bounded by retention, not by a peer cap.** The device holds at
  most 65,536 peers, which can't tell real Agents from attackers, so the server
  limits how long any bootstrap peer lives.

Bootstrap peers live only in the device's memory; nothing is written to the
API. The durations below are defaults; each can be changed globally (see
[Timing defaults](#timing-defaults)).

- **Every bootstrap peer has a fixed maximum lifetime from admission** (60
  seconds). Handshakes, keepalives, and `Register` calls can't extend it,
  whatever their result. At the deadline the server removes the peer and its
  address mapping. `WAITING` and `GRANTED` peers are no exception.
- **Peers that never call `Register` are removed after a few seconds** (10). A
  real Agent calls `Register` right after its handshake, so these peers need not
  hold capacity for the full lifetime.
- **Rejected registrations trigger prompt removal.** `PermissionDenied`
  schedules removal of the peer and its address mapping after a short grace
  period (2 seconds), so that the error response can leave the tunnel first.
  Later requests and handshakes can't postpone removal, and the grace period
  can't extend the maximum lifetime.
- **Removal doesn't change identity.** It doesn't clear a binding or end a
  session. The Agent reconnects with the same key on its next poll. If removal
  cuts off a response, the Agent retries under the normal retry contract.
- **Flood mitigation doesn't guarantee availability.** Under load, WireGuard
  requires a cookie round trip, which defeats spoofed source addresses, and
  rate limits handshakes per source IP. Fixed lifetimes keep callers from
  holding peers indefinitely, but sustained admission of new keys can still
  exhaust peer capacity or shared server resources.

### Register

`Register` is the one RPC on the bootstrap tunnel. It authenticates the caller,
finds work for it, and issues a session. Idle Agents poll it instead of
`GetAction`. The retry and status-code contract in
[AGENT_SERVER_RETRY.md](AGENT_SERVER_RETRY.md) applies to it as it does to
`GetAction` today.

#### The contract

A request carries:

- **The Agent ID** the caller claims.
- **Attributes**, used only by
  [auto discovery and enrollment](#auto-discovery-and-enrollment).
- **Evidence** of what the Agent can prove beyond its WireGuard key, named
  after its credential type. For `tpm`: the EK public key, the EK certificate
  if there is one, and the attestation key's public area. A WireGuard key needs
  none, because the tunnel proves it.
- **A challenge answer**, with its ticket, when the previous response was a
  challenge.

The caller's bootstrap key isn't in the request. The server takes it from the
tunnel, so a caller can only register the key it holds.

| Result | Meaning | Carries |
|---|---|---|
| `WAITING` | No Workflow has work for this caller now | Why the caller's last session ended, when the server can tell (see [Sessions](#sessions)); a redirect to the current bootstrap key during [key rotation](#key-rotation) |
| `CHALLENGE` | The credential needs proof beyond the tunnel | The challenge and an opaque ticket, both returned with the answer on the next poll |
| `GRANTED` | A session | The Workflow, the session private key and pre-shared key, the Agent's session tunnel address, the session server's public key, endpoint, and tunnel address, and the session's expiry, if it has one |
| `PermissionDenied` | A Workflow has work for this Agent ID, but the caller didn't authenticate as it | Nothing more; the refusal is logged and counted (see [Refusals and visibility](#refusals-and-visibility)) |
| `Aborted`, `Unavailable` | A write conflict, or a replica that isn't ready | Nothing; the Agent retries under the retry contract |

#### Finding the caller

`Register` matches callers only through Workflows. Every replica indexes the
`status.agents` entries of Workflows that haven't ended, from the Workflow
informer the Tink Server already runs, by pinned or bound WireGuard key, by EK
hash, and by Agent ID. Finding the caller is a few index lookups, whatever the
number of Hardware objects or Workflows.

1. **Find entries the caller matches.** An entry matches when its Agent ID is
   the request's Agent ID and the caller fits its credential: the caller's
   tunnel key is its WireGuard key, pinned or bound; or the caller's evidence
   names its EK hash; or it is a first-registered entry with no key bound yet.
2. **Keep the entries with work now.** An entry has work when its Workflow's
   current Workflow Task, the first that hasn't finished, targets it and is
   `WaitingForAgent` or `Running`, the Workflow isn't disabled, and the
   Workflow's deadline hasn't passed. In a Workflow with several Agents, each
   Agent gets its session when its own first Workflow Task comes up, not while
   another Agent's Workflow Tasks run before it.
3. **Without work, wait.** The answer is `WAITING`. When no Workflow that
   hasn't ended has an entry for the Agent ID at all,
   [auto discovery and enrollment](#auto-discovery-and-enrollment) may act
   first. If an entry for the Agent ID has work but the caller matched none of
   its credentials, the answer is `PermissionDenied`, and it is counted.
4. **Pick one.** When several Workflows have work for the caller, the oldest,
   by creation time and then namespace and name, goes first. An Agent works on
   one Workflow at a time; the next is granted on a later poll, once the first
   has no more work for it.
5. **Finish authenticating.** A TPM entry gets a `CHALLENGE` now, and the grant
   waits for its answer on the next poll. A challenge is issued only when there
   is something to grant or enroll, so idle polls cost no TPM operations. A
   first-registered entry binds the caller's key in the grant (see
   [First-registered bindings](#first-registered-bindings)).
6. **Grant** (see [Sessions](#sessions)). What happens depends on the entry's
   current session:

| The entry's session | Result |
|---|---|
| None | Granted. A first-registered entry binds the caller's key, if the optional source check passes. |
| Held by the caller's key | Re-issued with a new session key, which replaces the old one. This covers a lost response and an Agent restart. |
| Held by another key | First-registered: `PermissionDenied`, counted and logged. TPM: the caller's TPM has just vouched for its key, so the session moves to the caller's key and the old session key stops working. This is how a TPM Agent continues after a reboot. A pinned WireGuard key can't be held by another key. |

For a Workflow Task with `renderPolicy: OnCheckIn`, the Agent's check-in is
its first authenticated `Register` for it. A caller that doesn't authenticate
never causes a Workflow Task to render.

#### Challenges

A credential needs a challenge only when its type isn't the tunnel key. For a
WireGuard key, first-registered or pinned, the WireGuard handshake already
proves that the Agent holds it. This is a property of the WireGuard protocol,
which the WireGuard library implements; Tinkerbell writes no code for it, and
it is described here only to explain why no challenge is needed: the
handshake authenticates the Agent's static key with a Diffie–Hellman exchange
against the server's static key, rejects replayed handshakes, and derives its
session keys from a fresh server ephemeral key. A challenge would prove the
same key again. A TPM's EK can't take part in a WireGuard handshake, so a TPM
credential needs one, and so would a future type whose key is elsewhere.

The challenge rides on the polling the Agent already does: one `Register`
returns `CHALLENGE`, and the next answers it. The server keeps no state between
the two, so the answer can reach any replica. The state travels in the ticket
instead:

- The ticket holds the challenge's secret, the Agent ID, the EK hash, the
  attestation key's name, the caller's bootstrap key, and an expiry (see
  [Timing defaults](#timing-defaults)). It is encrypted and authenticated
  under a key derived from the PSK root (see [Server keys](#server-keys)). It
  must be encrypted, not only signed, because it carries the secret.
- An answer counts only if its ticket opens, hasn't expired, and names the same
  Agent and the bootstrap key the answer arrives through, and the answer
  matches.
- A ticket is useless to another key. The server doesn't track used tickets, so
  the same key can answer the same challenge again until the ticket expires,
  which gains it nothing.

#### Retries and replicas

- **The Agent makes one `Register` call at a time and acts only on the latest
  response.** If a response is lost and the Agent registers again, the re-issued
  session replaces the one it never received. If it does use a session that has
  since been replaced, the session handshake fails and the Agent registers
  again.
- **Writes are conditional.** Binding and granting write the Workflow's status
  with its `resourceVersion`, so two replicas can't both bind or both grant. The
  loser answers `Aborted`, and the Agent retries soon.
- **A replica that isn't ready doesn't guess.** Until its Workflow informer has
  synced, a replica answers `Register` with `Unavailable`, and its session
  device admits no keys.

### First-registered bindings

A binding says "this key is this Agent, for this Workflow." It is how a
first-registered key authenticates, for Hardware Agents whose Hardware pins no
credential. It isn't a separate object: it is the WireGuard key written into
the Agent's entry in `status.agents` at its first grant (see
[Agent identity](#agent-identity)). Workflow Agents never need one, because
their keys are always pinned.

A binding is the one place where authentication depends on authorization, on
purpose: it can only be created while a Workflow has work for the Agent, and it
lives and ends with that Workflow. That keeps an idle machine from being bound
ahead of its next Workflow.

- **An Agent is bound only while a Workflow has work for it.** An idle Agent
  gets `WAITING` and holds nothing. There is no lease, no renewal, and no
  release: a reboot or a new key between Workflows needs nothing cleared, and
  an attacker can't bind a machine ahead of its Workflow.
- **The first grant creates the binding.** The first key to call `Register`
  for the Agent while the Workflow has work for it is bound, in the same
  conditional status write as its session, so two replicas can't both bind.
- **It lasts until the Workflow ends**, meaning its `Succeeded` condition
  becomes `True` or `False` or it is deleted, or until an operator rebinds (see
  [Restarts, key changes, and rebind](#restarts-key-changes-and-rebind)). It
  doesn't expire in the middle of a Workflow, however long its Actions run.
- **Bootstrap keys need not be unique across Agent IDs.** A key may be bound or
  pinned for several Agent IDs. Each registration authenticates as the Agent ID
  it names; authenticating as one Agent gives no permission for another, and
  each session is for one Agent in one Workflow.

**Conflicts.** Another key calling `Register` for a bound Agent gets
`PermissionDenied`, which is counted and logged with the key and its UDP source
(see [Refusals and visibility](#refusals-and-visibility)); nothing is written to
the API. Bindings exist only while a Workflow is active, so a conflict is never
a stale binding left by an earlier boot: either the Agent's key changed in the
middle of the Workflow, or two keys claim the same Agent.

**No head start.** An Agent that is already waiting when its Workflow appears
has no advantage: it and any other caller race for the first grant, and a
caller that polls faster usually wins. Most Workflows start by booting the
machine, so its Agent's key is new either way. A pinned credential removes the
race.

**Optional source check.** With the source check on, a key can be bound only if
its UDP source IP, as the bootstrap device saw it, is one of the addresses the
Hardware assigns its interfaces
(`spec.networkInterfaces[].ipam.ipv4.address` and `.ipv6.address`), recorded in
the entry when the Workflow was initialized. An attacker then has to take over
that exact address on that segment, which is the trust Smee relies on today,
and from then on the key decides. A completed `Register` shows that the caller
receives packets at that address.

- Re-issued sessions and rebinds skip the check.
- It is off by default because it fails when NAT sits between the Agent and
  the server, or when the Agent reaches the server from an address the Hardware
  doesn't assign.
- It is meaningful only where Smee assigns the Hardware's addresses. Where
  another DHCP server assigns them, the Hardware's address may be absent or not
  the one in use, and the check fails or can't apply.

### Authentication policy

One flag, `--agent-authentication-policy`, decides whether Agents authenticate,
and which trust is accepted. The policy is about trust, not credential type: a
TPM credential is always pinned, so both `first-registered` and `pinned` accept
TPMs, and both accept Workflow Agents.

| Policy | Credentials accepted |
|---|---|
| `disabled` (default) | None. No tunnels; plain gRPC without authentication, as today (see [Enabling and rollback](#enabling-and-rollback)). |
| `first-registered` | Pinned and first-registered. A Hardware Agent without a pinned credential is bound to its first-registered key. |
| `pinned` | Only pinned credentials. An Agent without one can't get a session. |

`pinned` removes first-registered keys: every Agent proves itself with
something an operator set. `Register` enforces it: a caller for an entry
without a pinned credential is refused with `PermissionDenied`, counted as
`not_pinned`. The bootstrap device still admits every key, because a TPM
Agent's key is new every boot and can't be known ahead of time.

With `pinned`:

- There are no bindings. The source check never applies, and a rebind can only
  name a key, never clear one.
- Two things follow without settings of their own: auto discovery doesn't run,
  because the Hardware it creates pins no credential, and auto enrollment runs
  only for Hardware that pins one (see
  [Auto discovery and enrollment](#auto-discovery-and-enrollment)).
- A machine with a TPM needs only its EK hash, which doesn't change, so it needs
  no per-boot step. A machine without a TPM needs a pinned WireGuard key on
  persistent storage. A diskless machine without a TPM gets a new key every
  boot, so `pinned` doesn't suit it.

### Sessions

A session lets one Agent run its Workflow Tasks in one Workflow. A Workflow
whose Workflow Tasks target two Agents has two sessions, one per
`status.agents` entry. A session is reused for all of its Agent's Workflow
Tasks, including when another Agent's run in between (A, then B, then A
again); each request is still checked against the current Workflow Task (see
[Request authorization](#request-authorization)).

#### Granting

To grant a session, the server:

1. Generates a session key pair.
2. Derives the session's pre-shared key from the PSK root (see
   [Server keys](#server-keys)): HMAC-SHA256 over the Workflow's UID and the
   session public key. Each session, including a re-issued one, gets its own
   pre-shared key, and every replica can derive it, so it is never stored.
3. Writes the session to the entry, with the Workflow's `resourceVersion` so
   only one grant wins. If the Workflow's `status.startTime` isn't set yet, the
   same write sets it: the Agent is about to pick up work.
4. Returns the session private key and pre-shared key, with the session
   device's public key, endpoint, and tunnel address. The private key is never
   stored.

```yaml
status:
  startTime: "2026-10-22T20:10:00Z"
  agents:
    - target:
        hardwareRef:
          name: machine-1
      agentID: 3c:ec:ef:4c:4f:54
      credential: {}                          # see Agent identity
      session:
        bootstrapPublicKey: <base64>          # the key that was granted the session
        bootstrapEndpoint: 192.0.2.10:41641   # the UDP ip:port it registered from
        publicKey: <base64>                   # the session public key
        address: fdxx:xxxx:xxxx:1:hhhh:hhhh:hhhh:hhhh
        issuedAt: "2026-10-22T20:10:00Z"
        expiresAt: "2026-10-22T22:10:00Z"     # unset when the Workflow has no timeout
        endedAt: null                         # set when the session ends
        endReason: ""                         # why it ended
```

For a first-registered entry, the first grant also writes the binding to
`credential.wireguard.publicKey`. For a TPM entry, `bootstrapPublicKey` records
which key the TPM vouched for most recently.

#### The deadline

A session expires at the Workflow's deadline: `status.startTime` plus
`spec.timeoutSeconds`, truncated to whole seconds because that is what
Kubernetes stores. Every session in the Workflow has the same expiry, including
sessions granted later and re-issued ones, and nothing extends it. A Workflow
without `spec.timeoutSeconds` has no deadline, and its sessions don't expire;
they end for the other reasons below.

`expiresAt` and the response's expiry are an upper bound, not a promise of
access until then. Every replica refuses a session at or after its expiry with
its own clock, without waiting for the Workflow to be marked timed out, so a
delayed status update never extends access.

#### The session device

A session's address is derived from its session public key, as a bootstrap
address is. The session device admits a key only if an active session in its
index names it, with that session's `/128` and pre-shared key. Every replica
builds the index from its Workflow informer. The replica that grants a session
adds it as soon as its write succeeds, so the Agent's first handshake isn't
dropped while that replica's cache catches up. Other replicas drop the
handshake until their cache has the session, and WireGuard retries it.

#### Ending

A session ends when:

- no remaining Workflow Task in the Workflow targets its entry,
- the Workflow's `Succeeded` condition becomes `True` or `False`, or the
  Workflow is deleted,
- its expiry passes,
- an operator rebinds the entry (see
  [Restarts, key changes, and rebind](#restarts-key-changes-and-rebind)), or
- a re-issued session replaces it.

Every replica watches Workflows through the informer it already runs and
revokes a session key when its session ends. Revocation is immediate: requests
on that key are refused from then on. The peer is removed after a short grace
period (see [Timing defaults](#timing-defaults)), so the Agent's next request
gets an answer instead of timing out, and it returns to `Register` promptly. A
replica stops accepting an early-revoked key when its cache sees the change, so
a lagging replica accepts it a little longer, but never past its expiry. A
leaked session key is useless once revoked, and never works for another
Workflow or another Agent.

Revoking a session stops the Agent's access to the Tink Server, not a running
Action. An Action still ends only at its own timeout. Its report can no longer
be delivered, so the Agent drops it and logs why; nothing is lost, because the
Workflow has already moved on or ended without it.

**The Agent learns why its session ended, when the server can tell.** During
the grace period, requests on a revoked session get `Unauthenticated` with the
reason. Afterwards, `Register`'s `WAITING` response carries the reason to the
key that held the session, read from `endReason` in the entry. That works only
while the Workflow exists; after it is deleted, the Agent gets `WAITING` with
no reason. The Agent logs the reason once, not on every idle poll.

The entry stays in `status.agents` after its session ends. For a
first-registered entry, the binding still decides who can be granted again
until the Workflow ends, so the next boot's new key is refused.

#### On the Agent

The Agent keeps its session until the server removes it. It polls `GetAction`
on the session, including while another Agent's Workflow Tasks run between its
own, and doesn't call `Register`. It returns to `Register` when requests on the
session fail, and learns there whether it has another session.

### Request authorization

Every request that arrives through a tunnel is checked before its handler runs.
The server finds the caller's key from the tunnel source address; WireGuard
guarantees that one address maps to one key.

| Request | Arrives on | Allowed when |
|---|---|---|
| `Register` | Bootstrap tunnel | Always; the handler authenticates (see [Register](#register)) |
| `GetAction` | Session tunnel | The key's session is active, and the request's Agent ID is the session's. Only the session's Workflow is served, and only an Action of its current Workflow Task when that Workflow Task targets the session's entry. |
| `ReportActionStatus` | Session tunnel | Same, and the report names the session's Workflow and the Action the server last dispatched to this session |

- While another Agent's Workflow Tasks run, `GetAction` on a session returns no
  Action, not an error, so the Agent keeps polling.
- A report repeated for the same Action and state is accepted once and
  acknowledged again, so retries are safe.
- A report for an Action that isn't the one dispatched, or for a Workflow Task
  that has finished, gets `FailedPrecondition`, which the retry contract treats
  as a rejected report.
- Anything else gets `Unauthenticated` or `PermissionDenied`.

The request's Agent ID remains as a consistency check; the session key decides.

### Restarts, key changes, and rebind

**Agent restart** (a crash, an OOM kill, an upgrade) without a reboot: the
Agent reloads its key from `/run`, so its entry still names it. Its new
bootstrap device has a new UDP source port, so the server drops the old
bootstrap peer on the first handshake from the new source (see
[Admitting bootstrap peers](#admitting-bootstrap-peers)). `Register` then
re-issues its session, and `GetAction` serves the Action that was in progress
again, as it already does after a server restart. The interrupted Action runs
again. Nothing opens a window for another key.

**Reboot with a pinned credential:** an Agent with a pinned WireGuard key
brings back the same key, and a TPM Agent brings a new key that its TPM vouches
for. Either way `Register` authenticates it and grants the session again; for a
TPM, the session moves to the new key. It works like an Agent restart.

**New key in the middle of a Workflow** (a reboot with a first-registered key,
or a pinned WireGuard key that was replaced): the Workflow is never handed to
another key automatically. `Register` from the new key gets
`PermissionDenied`, and the refusal is counted and logged with the Agent ID,
the new key, and its UDP source. The Agent also logs its public key at startup
and with every refusal. Left alone, the Workflow ends at its timeout, or never
if it has none.

To continue it, an operator rebinds the entry to the new key with an annotation
on the Workflow. It names the entry by its target:

```yaml
metadata:
  annotations:
    tinkerbell.org/agent-rebind: "hardwareRef/machine-1=<new bootstrap public key, base64>"
    # or: "agentID/switch-setup=<new bootstrap public key, base64>"
```

- Every replica sees the annotation through its Workflow informer. One applies
  it with a conditional status write: it sets the entry's
  `credential.wireguard.publicKey` to the named key and ends the entry's
  session, so the old key loses access at once. It then removes the annotation
  and logs the rebind.
- It applies to any entry with a WireGuard credential, pinned or
  first-registered. For a pinned entry it replaces the key the snapshot trusts,
  in this Workflow only; the Hardware or `spec.agents` is unchanged.
- An empty key (`hardwareRef/machine-1=`) clears a first-registered entry's
  binding without naming a new key, so the next key to `Register` is bound.
  Pinned entries, and every entry under the `pinned` policy, must name a key.
- It is ignored, logged, and removed for a TPM entry. A TPM changes only when
  it is replaced, and a replaced TPM needs a new Workflow, initialized after
  its Hardware names the new EK hash.
- Editing a Hardware's `spec.agent.authentication` doesn't affect running
  Workflows (see [Agent identity](#agent-identity)).

The named key's next `Register` gets a new session, and `GetAction` serves the
interrupted Action again. Because the operator names one key, no race opens.

**Evicting an attacker.** The same rebind is the response when an attacker won
the first grant: rebind to the real Agent's key, which the Agent logs and the
server logs with the refusal. The other key loses its session and can't be
granted again while the entry names the real key. Banning the key itself would
add little, because keys are free.

If the last Action reboots the machine before it reports, the session lives
until the Workflow ends, but its key existed only in the old boot's Agent
process.

### Refusals and visibility

Refusals aren't recorded on API objects. Keys are free, so an attacker who
presented a new key on every poll would otherwise force one status write per
key. Instead:

- **Logs.** The server logs each refused key at V(2), with the Agent ID, the
  key's UDP source, and the key the entry accepts.
- **Authentication failures** are counted in
  `tink_server_agent_authentication_failures_total{type, trust, reason}`. The
  reasons:

  | Reason | The caller |
  |---|---|
  | `wireguard_key` | Isn't the pinned WireGuard key |
  | `tpm_ek` | Sent no TPM evidence, or evidence naming another EK |
  | `tpm_challenge` | Answered the challenge wrongly |
  | `bound_key` | Isn't the key a first-registered entry is bound to |
  | `enrollment_key` | Isn't the key that enrolled the Workflow |
  | `source_check` | Failed the optional source check |
  | `not_pinned` | Matched an entry without a pinned credential, under the `pinned` policy |
  | `address_conflict` | Derived a tunnel address that another key holds |

  The labels are fixed sets, so the metric's cardinality is too. A rise means
  an attempted takeover, or an Agent that lost its key and needs a rebind.
- **Authorization denials** are counted separately, in
  `tink_server_agent_authorization_denials_total{reason}`: a grant past the
  deadline, a request for another Workflow, Workflow Task, or Action, or a
  request on an ended session. `WAITING` isn't a denial: an Agent with nothing
  to run isn't counted.

None of this stops a Workflow. Failing it instead would let anyone who knows an
Agent ID stop it.

### Agent lifecycle

1. CaptainOS boots and starts the Agent, which reads the `tinkerbell_wg_*`
   parameters from the kernel command line (see
   [What the Agent learns at boot](#what-the-agent-learns-at-boot)).
2. The Agent loads its key, a pinned key or the one an earlier run left in
   `/run`, or generates one, and brings up the bootstrap tunnel. If it finds a
   TPM, it creates its EK and attestation key and logs the EK hash.
3. It polls `Register`. The usual answers are `WAITING`, `CHALLENGE` (answered
   on the next poll), and `GRANTED`.
4. On `GRANTED` it brings up a session device with the issued key and runs its
   Workflow Tasks over it with `GetAction` and `ReportActionStatus`.
5. It keeps the session and polls `GetAction` on it. When requests on the
   session fail, because the server ended it or the tunnel broke, it tears the
   session device down, logs why the session ended, and goes back to step 3.

The Agent never says goodbye. Its bootstrap peer expires, and its bindings and
sessions end with their Workflows.

### Server keys

The Tink Server has three secrets and one setting:

| Key | What it is | Who learns it |
|---|---|---|
| Bootstrap device private key | A WireGuard key | Agents learn its public key from boot parameters |
| Session device private key | A WireGuard key, different from the bootstrap key | Agents learn its public key from `GRANTED` |
| PSK root | 32 random bytes | Nobody. It never leaves the server. |
| Tunnel prefix | A random ULA `/48`, not a secret | Agents learn it from boot parameters |

The PSK root isn't a pre-shared key. Each session's pre-shared key is derived
from it (see [Granting](#granting)), and that derived key is what the Agent
receives. The root also keys the challenge tickets (see
[Challenges](#challenges)), through a key derived from it under its own label,
so that no ticket key can equal a pre-shared key.

The operator provides the keys as files, typically from a Secret mounted into
the Tinkerbell pod. The server reads them at startup; it neither creates nor
reads Secrets through the API, so it needs no new RBAC. Every replica mounts
the same files, which keeps their devices and derived keys in step. When the
policy isn't `disabled`, a missing or malformed key fails startup.

### Key rotation

Rotation follows [headscale](https://github.com/juanfont/headscale), which
keeps its server key in a file and rotates it by replacing the file and
restarting, with no slots or rotation state. That works for headscale because
its clients don't pin the server key: they fetch it over TLS. Here, Agents
learn the bootstrap key from the boot parameters Smee writes on every boot, and
the session key from `Register`. So:

- **Keys are files, and rotating one means replacing its file and
  restarting.** The server keeps no rotation state and tracks no deadlines; the
  operator decides when an overlap ends.
- **Session key and PSK root: no overlap.** Agents learn these only through
  `Register`. After a restart with a new one, an Agent's session stops working:
  its handshake goes to a key the server no longer has, or uses a pre-shared
  key the server no longer derives. The Agent bounds each call through the
  session tunnel, then returns to `Register`. Its entry is still in the
  Workflow's status, so it gets a re-issued session on the new key. A running
  Action carries on, and its report goes over the new session. A new PSK root
  also voids outstanding challenge tickets; their Agents get a new challenge on
  the next poll.
- **Bootstrap key: an optional previous key that only redirects.** New boots
  learn the new key from Smee, but Agents already running know only the old key
  and port. During a rotation the server can run a second bootstrap device with
  the old key on the old port. It answers every `Register` with `WAITING` and a
  redirect to the current key and endpoint. It grants nothing and creates
  nothing. The redirect arrives over the old tunnel, which is authenticated, so
  the Agent trusts it. The Agent switches, keeping its own key, and remembers
  the new server until it reboots, so an Agent restart doesn't fall back to the
  old key.
- **A WireGuard device has exactly one key,** so the old key keeps the old port
  and the new key takes another. Bootstrap ports alternate between two values
  across rotations.

Rotating the bootstrap key:

1. Generate a new key. Configure it as the bootstrap key on a different port,
   and the old key and port as the previous bootstrap key.
2. Restart. Smee advertises the new key and port from then on.
3. Watch the count of `Register` calls on the previous bootstrap device. Remove
   the previous key, and restart again, once that count has stayed at zero for
   longer than an idle Agent's poll interval, and every Workflow that was
   running at the rotation has ended or its Agents have moved.

Without the previous key, Agents booted with the old key that are idle or
waiting can't register until they reboot. Agents already in a session finish
their Workflow, unless the session key rotated too.

With several replicas, a rolling restart briefly leaves replicas with different
keys, so some Agents register more than once. It settles once every replica
runs the new keys. Restarting them together avoids the churn.

Rotating the prefix changes every tunnel address, and Agents that were
redirected keep the old prefix. Change it only with a reboot of the affected
machines.

### Enabling and rollback

The authentication policy also decides the transport:

| Policy | Plain gRPC | Tunnels | Authorization |
|---|---|---|---|
| `disabled` (default) | Yes | No | None, as today |
| `first-registered`, `pinned` | No; gRPC only in the tunnels | Yes | Enforced |

No policy serves both. Plain gRPC next to the tunnels would let anyone pose as
an Agent without a pinned credential on the plain path, with nothing to report
it, and would need a second authorization path on the plain listener. Agents
move over together instead, and only the Agent image changes first:

1. With the policy still `disabled`, point `tink_worker_image` at an Agent that
   supports WireGuard. Smee writes no `tinkerbell_wg_*` parameters, so the Agent
   uses plain gRPC, as today. CaptainOS pulls whichever image the parameter
   names, so this needs no CaptainOS release.
2. When no Workflows are running, set the policy to `first-registered` or
   `pinned`. Smee writes the `tinkerbell_wg_*` parameters from then on, so
   Agents that boot use the tunnels. Most Workflows start by netbooting the
   machine, so most Agents move over on their own.
3. Reboot machines whose Agents were already running. They booted without the
   parameters, so they keep calling plain gRPC, which no longer answers.
   Agents that don't run on CaptainOS, such as Workflow Agents, are restarted
   with the new settings.

Rolling back is the reverse: set the policy to `disabled`, and reboot machines
that booted with the parameters, because they keep using the tunnels.

An Agent's transport is fixed for its boot by its boot parameters. It never
falls back from the tunnels to plain gRPC, and it learns a new bootstrap key
only through an authenticated redirect. So making an Agent use plain gRPC, or
another server, takes changing its boot parameters, which already lets an
attacker replace its kernel and initramfs (see [Security](#security)).

The configuration this adds to Tinkerbell is the authentication policy, the
three server key files and the prefix, the bootstrap and session ports, the
optional previous bootstrap key and port, the optional source check, and the
[timing defaults](#timing-defaults). The Helm chart mounts the keys from a
Secret and exposes both UDP ports. The Agent adds a key file location, a switch
to turn the TPM off, and its call bound. Their names are left to the
implementation.

### Timing defaults

Each of these has a default that suits a typical provisioning network, and
each can be changed globally: the server values for all of Tinkerbell, the
call bound for each Agent. None is set per Hardware or per Workflow.

| Value | Default | What it trades off |
|---|---|---|
| Bootstrap peer maximum lifetime | 60 seconds | Longer holds peer capacity longer; shorter makes slow networks reconnect more often |
| Bootstrap peer lifetime without a `Register` | 10 seconds | How long a handshake with no `Register` holds capacity |
| Bootstrap peer removal after `PermissionDenied` | 2 seconds | Time for the refusal to leave the tunnel before the peer goes |
| Revoked session peer grace period | 15 seconds | Time for an Agent to learn why its session ended instead of timing out |
| Challenge ticket expiry | 30 seconds | Time a TPM Agent has to answer a challenge before it must ask for a new one |
| Bound on each call through the session tunnel (Agent) | 15 seconds | How soon an Agent returns to `Register` after a session key or PSK root rotation; a few WireGuard handshake retries, which come every 5 seconds |

### API changes

This design proposes these v1alpha2 changes:

- **Hardware `spec.agent.authentication`:** validation that at most one
  credential type is set, and that `tpm` names an EK hash. `spec.agent.attestation`
  is reserved (see [Future work](#future-work)).
- **Workflow `status.agents`:** one entry per distinct target, each with
  `target`, `agentID`, `credential`, and `session`, as shown in
  [Agent identity](#agent-identity) and [Sessions](#sessions).
- **Two Workflow annotations:** `tinkerbell.org/agent-rebind` (see
  [Restarts, key changes, and rebind](#restarts-key-changes-and-rebind)) and
  `tinkerbell.org/enrollment-agent-key` (see
  [Auto enrollment](#auto-enrollment)).
- **One Workflow reason,** `AgentUndefined`, for a `hardwareRef` target whose
  Hardware has no `spec.agent.id` (see [Agent identity](#agent-identity)).

There are no new conditions, and Hardware gets no status: bindings and sessions
live in the Workflow.

## Auto discovery and enrollment

Auto discovery creates identities, and auto enrollment creates work. Both are
optional, both trust the first caller, and both run in `Register`. They are the
only places this design reads Hardware by Agent ID, and they act only when no
Workflow that hasn't ended has an entry for the caller's Agent ID. Either way,
`Register` returns `WAITING`: whatever they create is granted through the
normal path on a later poll.

Enrollment works only through Hardware. When both are on, discovery runs
first, so an unknown Agent gets Hardware and then enrolls through it, in the
same `Register` call.

### Auto discovery

Auto discovery creates Hardware for an Agent ID that no Hardware names, with
`spec.agent.id` and the Agent's reported attributes, marked as discovered. A
global setting decides its `spec.workflows.enrollmentEnabled`, as in v1alpha1.
That Hardware pins no credential, so Workflows initialized for it use a
first-registered key until an operator pins one.

A caller can have discovery create Hardware for an Agent ID before the operator
adds it, so an operator should look for discovered Hardware with the same Agent
ID first. Under the `pinned` policy, discovery doesn't run.

### Auto enrollment

Auto enrollment matches the Agent's reported attributes against the
`workflowAutoCreation` rules of Policies, and the winning rule creates one
Workflow in its Policy's namespace. It runs only for an Agent whose Hardware
has `spec.workflows.enrollmentEnabled` set to `true`, and the created Workflow
Tasks target that Hardware with `hardwareRef`. An Agent ID that no Hardware
names isn't enrolled; with discovery on, it has Hardware by then. Whether the
Workflow can be taken over depends on the Hardware's credential:

- **A pinned credential:** the caller must pass it before anything is created.
  A pinned WireGuard key must be the caller's key, and a TPM Agent answers its
  challenge first.
- **A first-registered key:** the Workflow must belong to the enrolling key
  from the start, or another caller could claim it while it is initialized.
  The key is written in the create request itself, in the
  `tinkerbell.org/enrollment-agent-key` annotation, and the Tink Controller
  records it as the entry's bound key when it takes the snapshot. A different
  key is refused, counted as `enrollment_key`.

Under the `pinned` policy, only Hardware with a pinned credential enrolls.

**What WireGuard can't fix.** Enrollment trusts the first caller. The
attributes it matches are reported by the Agent itself, so anyone who can reach
the bootstrap tunnel can fake them, match a rule, and receive its Workflow's
Actions, including any secrets in them. That's true today too. Rules should not
create Workflows that carry secrets, and operators who can't accept this should
leave auto enrollment off.

## Security

The attacker sits on the provisioning network. They can sniff traffic, spoof MAC
and IP addresses, fetch iPXE scripts, and send anything to Tinkerbell's ports.
They can't compromise the Tinkerbell control plane or the Kubernetes API, and
they can't write Tinkerbell objects.

### Transport and boot

| Attack | Today | With this design |
|---|---|---|
| Read Actions and their secrets in transit | Possible without TLS | Encrypted |
| Flood the bootstrap device | n/a | Cookies and per-IP handshake rate limiting mitigate floods. Every bootstrap peer has a fixed maximum lifetime, and missing or refused registrations remove it sooner (see [Admitting bootstrap peers](#admitting-bootstrap-peers)). Running Workflows use a separate session device, but sustained floods can still exhaust bootstrap capacity or shared server resources. |
| Change the iPXE script to swap the server key | Can already swap the kernel and initramfs | Unchanged: the key has the same protection as the kernel and initramfs. The boot path is the trust anchor for the bootstrap key, as TLS is for headscale's server key. |
| Redirect a running Agent to a fake server | n/a | No. A new bootstrap key reaches a running Agent only as a redirect over the old tunnel, which is authenticated (see [Key rotation](#key-rotation)). |
| Make an Agent fall back to plain gRPC | n/a | Only by changing its boot parameters, which already allows replacing its kernel. The Agent never falls back on its own (see [Enabling and rollback](#enabling-and-rollback)). |

### Authentication

| Attack | Today | With this design |
|---|---|---|
| Pose as another Agent | Succeeds | Only as its bound key, or as a key its pinned credential authenticates |
| Pose as an Agent with a pinned credential | Succeeds | No. For a pinned WireGuard key, only that key is accepted; for a TPM, only a key the pinned TPM vouches for. There is no binding to race for. |
| Answer a TPM challenge without the TPM | n/a | No. Only the TPM holding the pinned EK can recover the secret, and answering for another key would need code running on that machine (see [TPM](#tpm)). |
| Replay a TPM challenge answer | n/a | No. The ticket names the bootstrap key that asked, and expires (see [Challenges](#challenges)). |
| Relay a TPM challenge through a fake server | n/a | No. The answer names the server key the Agent sees, so a relayed answer doesn't match (see [TPM](#tpm)). |
| Win a Workflow's first grant | n/a | Not for an Agent with a pinned credential, nor under `pinned`. Otherwise, for a first-registered key, only between the Workflow having work for it and the real Agent's first `Register`. With the source check on, also only from that Hardware's address. The real Agent is then refused, the refusal is counted and logged, and the operator rebinds to the real key. |
| Bind an idle machine ahead of its next Workflow | n/a | No. Nothing is bound until a Workflow has work for the Agent. |
| Change the key a running Workflow trusts by editing Hardware | n/a | No. A Workflow's snapshot is never refreshed; only a rebind changes it. |
| Declare a new Agent identity | n/a | Needs write access to Workflows, through `spec.agents`, or to Hardware |
| Get an identity through discovery or enrollment | Succeeds | Still succeeds when those are enabled, but nothing the caller gets is pinned by an operator (see [Auto discovery and enrollment](#auto-discovery-and-enrollment)). Under `pinned`, discovery is off and only Hardware with a pinned credential enrolls. |

### Authorization

| Attack | Today | With this design |
|---|---|---|
| Fetch another Agent's Actions | Succeeds | Needs that Agent's session, which only its authenticated credential gets |
| Report false Action status | Succeeds | Needs the session, and only for the session's Workflow, its current Workflow Task, and the Action dispatched to it |
| Take over a running Workflow | Succeeds | No. Each entry names one credential, and only an operator can change it. |
| Use a captured session key later | n/a | No. It's revoked when its session ends. |
| Reach the Workflow service with any other key | Succeeds | No. The session device admits only granted keys. |
| Get a Workflow through enrollment | Succeeds | Still succeeds when enabled. The Workflow belongs to the caller's key, so it can't be taken from them, but nothing proves who they are. |

### Residual risks

Transport:

- **Bootstrap availability is not guaranteed.** A caller can't extend a peer's
  lifetime by calling `Register` or renewing handshakes, but can keep
  reconnecting with fresh keys. Retained state depends on the admission rate
  and peer lifetime, and a high enough sustained rate can still deny service.
- **An unverified handshake initiation can reset a bootstrap peer.** The server
  drops a bootstrap peer when an initiation for its key arrives from a new
  source, before the initiation is verified. A replayed initiation can cost a
  real Agent one retry; it can't bind or reach anything.
- **The server key files**, and the Secret they come from, are a trust anchor.

Authentication:

- **First-registered keys** for Hardware Agents without a pinned credential.
  An attacker who calls `Register` first after a Workflow has work gets its
  session, and an Agent that was already waiting has no head start. A pinned
  credential removes this, and the `pinned` policy removes it for every Agent;
  otherwise the source check narrows who can bind, and the failure metric and a
  rebind are the response.
- **Discovery can create Hardware first,** for an Agent ID before the operator
  adds it.
- **Refusals don't stop an attacker who bound first.** They are only counted
  and logged, so a session already granted to the wrong key stays active until
  an operator rebinds. Refusals aren't written to API objects, so an operator
  relies on the metric and logs to notice one.
- **A revoked key stays trusted by running Workflows.** Removing a pinned key
  or EK hash from Hardware affects only new Workflows; Workflows already
  initialized trust it until they end, are deleted, or are rebound.
- **Write access decides identity.** Write access to Hardware decides how its
  Agent authenticates in new Workflows; write access to Workflows declares
  Workflow Agents and rebinds entries.
- **A pinned WireGuard key is trusted as set.** Nothing proves where it's kept,
  or that the key file wasn't copied off the machine.
- **A pinned EK hash is trusted as set.** It names one TPM, but that the TPM is
  in the machine the Hardware describes is only as good as the inventory the
  hash came from.
- **Reusing a bootstrap key shares its compromise.** A stolen key can get
  sessions for every entry that trusts it. Independently generated keys are
  recommended, but uniqueness isn't enforced.

Authorization:

- **Auto enrollment trusts the first caller** and self-reported attributes.
  Under `pinned`, only Hardware with a pinned credential enrolls.
- **Write access to Workflows decides what Agents run,** as it does today.
- **The server knows each session private key** when it grants it. That
  doesn't weaken anything, because the server is the only party that trusts the
  key, and it doesn't store it.
- **Actions run with the Agent's access.** Privileged Actions can read the
  Agent's key file or memory, and use its TPM.

## Dependencies

- **Tailscale's fork of wireguard-go**, with gVisor's netstack for the
  userspace network stack. The fork adds what this design needs and upstream
  wireguard-go lacks: peers created on demand from a lookup callback, a
  pre-shared key per peer, and the hybrid post-quantum handshake.
- **go-tpm** for TPM credentials: the Agent's TPM commands, and the server's
  half of credential activation, which runs in software. It is pure Go, so no
  cgo and no tpm2-tss.
- **Not** the `tailscale.com` module, and no DERP relay.
- Agents need direct UDP to the server. There is no NAT traversal beyond the
  Agent initiating the connection and keeping its mapping alive.

## Operations

- **Replicas.** Entries, bindings, and sessions are in the API, every replica
  mounts the same key files, and pre-shared keys are derived. Challenge tickets
  carry their own state. So any replica can serve any Agent, as long as the
  load balancer keeps each Agent's UDP flow on one replica. Every replica
  watches Workflows to revoke ended sessions.
- **API writes.** Idle Agents cost none. Each Workflow's entries are written
  once, when it is initialized. Each grant, re-issue, and rebind costs one
  Workflow status write. Refused keys cost none.
- **MTU.** The tunnel MTU is 1420. Underlay networks with less than 1500 bytes
  need a lower value.
- **Logs.** Idle Agents poll every few seconds, so routine `Register` answers
  are logged only at V(1), refused keys at V(2), and only server and backend
  failures and session grants by default. Polling less often when idle would
  cut logs and load, but lengthen the window for a first-registered key.
- **Metrics.** Authentication failures and authorization denials (see
  [Refusals and visibility](#refusals-and-visibility)), and `Register` calls per
  bootstrap device (see [Key rotation](#key-rotation)). Also: peers per device,
  bootstrap peers removed by reason (maximum lifetime, no `Register`, refused
  registration, moved source), bindings, sessions granted and ended, and
  rebinds.

## Alternatives considered

### Tunnels and keys

- **One device for both tunnels,** with request authorization alone keeping
  bootstrap keys away from the Workflow service. Fewer ports, but a bug in one
  check would expose Workflows, and a flood of bootstrap handshakes would share
  a device with running Workflows.
- **The Agent's bootstrap key as its only key.** No server-issued key, so no
  per-Workflow credential that dies with the Workflow.
- **The Agent generates its session key** and sends the public half. No
  stronger, because the server is the only party that trusts the key, and it
  adds a key exchange step.
- **A session per Workflow Task** instead of per Agent per Workflow. Rejected:
  an Agent whose Workflow Tasks alternate with another Agent's would register
  again for each one, and each Workflow Task would cost a status write. Request
  authorization already limits a session to the current Workflow Task.
- **mTLS.** Not pursued.
- **tailcat.** The same WireGuard model plus NAT traversal, but it needs a DERP
  relay, pulls in `tailscale.com`, has no API or wire stability promise, and its
  threat model doesn't yet cover hostile peers.

### Identity and bindings

- **Identity only on Hardware, with Workflows only authorizing.** Rejected:
  Agents without Hardware, such as administrative Agents, would need Hardware
  objects that describe no machine. v1alpha2 Workflow Agents give them an
  identity scoped to the Workflow that uses them.
- **Look up the caller's Hardware on each `Register`.** Rejected: an edit to
  Hardware would change, mid-Workflow, which key a running Workflow trusts, and
  authentication would need a Hardware index beside the Workflow one. Matching
  only through Workflow snapshots keeps one path for both kinds of Agent.
- **Refresh the snapshot when Hardware changes.** Rejected: it needs a Hardware
  watcher, and it lets a Hardware edit hand a running Workflow to another key
  without the rebind's explicit, per-Workflow step.
- **A separate identity object** (for example `Agent`). Rejected: Hardware
  serves machines and Workflow Agents serve the rest, with no new object.
- **Idle bindings:** bind an Agent to its Hardware before a Workflow exists,
  with a lease the Agent renews. Rejected. An attacker could bind a powered-off
  or idle machine ahead of its next Workflow. It needs a lease, renewals, and a
  Hardware status write per idle Agent; a reboot waits for the lease; and a
  release call can't cover a BMC hard power-off. It only helps an Agent that is
  already waiting when its Workflow appears, and a pinned credential covers
  that.
- **Smee netboot ends a binding.** Rejected: any machine on the network can make
  a netboot request, so this would let anyone reopen the binding window.
- **Hand a Workflow over to a new key automatically** after a reboot. Rejected:
  whoever registered first after the reboot would get the rest of the Workflow.
- **A policy ConfigMap** for pinned keys and a deny list. Rejected: pinned keys
  belong with the identity they authenticate, and a deny list adds little,
  because keys are free and addresses can change. Rebinding evicts a key.
- **The rebind annotation on the Hardware.** Rejected: applying it needs a
  Hardware watcher, and it would affect every Workflow at once. The annotation
  goes on the Workflow it applies to.
- **Enrollment without Hardware,** as v1alpha1 allows: an Agent ID that no
  Hardware names gets a Workflow, here as a Workflow Agent pinned to the
  caller's key. Rejected: it is a second enrollment path, with its own
  identity shape and its own checks. Through Hardware, `enrollmentEnabled` and
  the Hardware's namespace decide every enrollment, and an operator can find,
  pin, or disable an enrolled Agent in one place. Enabling discovery gives an
  unknown Agent Hardware first, so it keeps the v1alpha1 behavior through the
  Hardware path.
- **Enrollment instead of discovery when both are on.** Rejected, with
  enrollment without Hardware: enrollment always follows the Hardware path.
- **Conditions on the Workflow or Hardware for refused keys.** Rejected: keys
  are free, so an attacker presenting a new key on every poll would force a
  status write per key. Refusals are counted and logged instead.

### TPMs and other devices

- **The device performs WireGuard's private key operations,** so the key never
  leaves it. WireGuard uses its static key for X25519 Diffie–Hellman on every
  handshake, so a TPM would have to perform X25519. Recent TCG specifications
  add Curve25519, but shipping TPMs implement only NIST curves, as do most
  HSMs. It would also need a patch that Tinkerbell carries on top of
  Tailscale's fork. Not pursued: a TPM credential authenticates by the TPM
  without the TPM holding the WireGuard key.
- **A key derived deterministically by the device:** an HMAC, under a key that
  never leaves the TPM, HSM, or security key, of a fixed label, turned into an
  X25519 key. It needs no stored blob, but the derived key is in the Agent's
  memory like any other key. Not pursued.
- **The device signs each boot's WireGuard key** at `Register`, against a
  device public key the Hardware lists. This is what a TPM credential does,
  with credential activation and the tunnel binding the key instead of a
  signature. For HSMs and security keys it isn't pursued.
- **A WireGuard key sealed to the TPM,** pinned as a WireGuard key. The TPM
  protects the key at rest, but the key needs onboarding into the Hardware, a
  CaptainOS unit to unseal it, and a PCR policy to keep Actions from unsealing
  it again; sealing to PCRs also breaks when the boot chain changes. A TPM
  credential needs none of these, and nothing is stored.
- **A streaming `Register`** for the TPM challenge. Rejected: Tinkerbell has no
  streaming RPCs, and adding the first one for a single round trip adds
  complexity. The polling loop already carries the round trip.
- **A separate `Challenge` RPC.** The same stateless ticket, with one more
  method and no benefit over a `CHALLENGE` result.
- **Validating EK certificates against TPM manufacturer CAs** instead of
  pinning EK hashes. A valid certificate proves a TPM is genuine, not which
  machine it's in, so a pinned hash is needed anyway. Possible as an addition
  (see [Future work](#future-work)).
- **Admitting only pinned keys at the bootstrap device** under the `pinned`
  policy. Rejected: a TPM Agent's key is new every boot. A second bootstrap
  device just for pinned WireGuard keys could do it, at the cost of another
  port.
- **Tinkerbell delivers each Agent's key** on the kernel command line, in a
  per-host initramfs, or on BMC virtual media. Each delivery path is weaker than
  a key generated on the machine, or works only with virtual-media boot.

### Enabling and server keys

- **Fetching the bootstrap key at runtime,** as Tailscale clients fetch
  headscale's key: Smee serves the current key, and an Agent fetches it again
  when handshakes fail. Rejected over plain HTTP: a network attacker could block
  the Agent's UDP, then answer the fetch with their own server's key, at any
  time rather than only at boot, and a fake server can hand the Agent Actions.
  Acceptable only over verified TLS. The authenticated redirect covers running
  Agents instead.
- **Discovering WireGuard from the Tink Server,** through an unauthenticated
  RPC on the plain gRPC listener that returns the bootstrap key, ports, and
  prefix, or says WireGuard is off. Rejected: the answer becomes a second trust
  anchor beside the boot path. Without verified TLS, an attacker in the middle
  can claim WireGuard is off, so the Agent falls back to plain gRPC, or hand out
  their own server's key. With verified TLS it is no stronger than boot
  parameters, because the TLS settings are boot parameters too.
- **An `optional` mode,** serving plain gRPC next to the tunnels so that Agents
  move over one at a time. Rejected: Agents without a pinned credential can be
  impersonated on the plain path, with nothing to report it, and it needs a
  second authorization path on the plain listener. Upgrading the Agent image
  first, then changing the policy, moves Agents over; the cost is rebooting
  Agents that were already running.
- **Key slots with rotation states** and a migration deadline tracked by the
  server. Rejected: replacing key files and restarting, with an optional
  previous bootstrap key, does the same with no state.
- **The server generates its keys and stores them in a Secret on first start.**
  Rejected: it needs RBAC to create and update Secrets. Generating missing keys
  could help installs without Kubernetes, as an explicit opt-in.
- **Syslog through the session tunnel,** attributed by key. Left out of this
  design.

## Verification

The design is verified end to end with these behaviors, each under the policy
it applies to:

- **Enabling:** moving from `disabled` by upgrading only the Agent image, then
  changing the policy; rolling back.
- **Hardware Agents:** an Agent with a first-registered key is bound and runs
  its Workflow; a second key for the same entry is refused; the source check
  refuses a key from another address.
- **Workflow Agents:** a Workflow with a Workflow Agent and a Hardware Agent
  whose Workflow Tasks alternate; each Agent keeps one session and gets no
  Action while the other's Workflow Tasks run.
- **Pinned credentials:** a pinned WireGuard Agent and a TPM Agent reboot in
  the middle of a Workflow and continue; a TPM Agent with another EK, a wrong
  answer, or an answer relayed through another server key is refused; under
  `pinned`, first-registered entries are refused.
- **Snapshots:** editing Hardware doesn't change a running Workflow; a rebind
  does, for first-registered and pinned WireGuard entries.
- **Restarts:** an Agent restart in the middle of an Action continues on the
  same key.
- **Sessions:** a session ends at the deadline, when the Workflow ends, when no
  Workflow Task remains for its Agent, and on rebind; ended and other keys are
  refused; a Workflow without a timeout has sessions without expiry.
- **Enrollment and discovery:** an Agent with Hardware enrolls and only its key
  is granted; an Agent ID with no Hardware isn't enrolled when discovery is
  off, and is discovered and then enrolled in one `Register` when it is on;
  discovery is off under `pinned`.
- **Initialization:** a `hardwareRef` target whose Hardware has no
  `spec.agent.id` fails the Workflow with `AgentUndefined`.
- **Rotation:** each server key is rotated while Agents are idle and in the
  middle of a Workflow, and the previous bootstrap key redirects running Agents.
- **Replicas:** a grant on one replica is served by another, and a replica
  whose cache hasn't synced answers `Unavailable`.

## Future work

- **Manual approval.** A binding stays pending until an operator approves it,
  like kubelet CSR approval. It removes first-registered keys at the cost of a
  manual step per Workflow.
- **One-time enrollment token.** Smee puts a single-use random value in the
  kernel parameters for each boot, and `Register` must present it to bind. It
  narrows the window to whoever fetched that boot's script.
- **SPIFFE identities.** A SPIFFE credential type,
  `spec.agent.authentication.spiffe.id: spiffe://<trust domain>/...`. A SPIRE
  agent on the machine attests it, for example with spire-tpm-plugin, whose
  `tpm:pub_hash` selector is the same hash as a TPM credential's. The Agent
  gets an X.509-SVID from the SPIRE Workload API, sends it as `spiffe`
  evidence, and signs the challenge with its key: proof of possession, bound to
  the tunnel like a TPM credential. The server checks the SVID against the
  trust domain's bundle. It fits the existing evidence, challenge, credential,
  and refusal reasons, with no new shape. Tinkerbell can name Hardware Agents
  `spiffe://<trust domain>/tinkerbell/hardware/<namespace>/<name>` and Workflow
  Agents
  `spiffe://<trust domain>/tinkerbell/workflow/<namespace>/<name>/agent/<id>`.
  JWT-SVIDs are bearer tokens, so X.509-SVIDs are preferred.
- **Attestation,** in `spec.agent.attestation`, reserved for it. It would hold
  appraisal policy: trusted TPM manufacturer CAs for the EK certificate the
  Agent already sends, or a reference to them; an expected platform certificate
  serial; and required PCR values or a reference to a measured-boot policy.
  Appraisal results, with when they were made, belong in Hardware status, not
  spec. They would feed authorization, as a third input next to the credential
  and the Workflow: for example, grant a session only to a machine whose
  attestation passed in this boot. Authentication doesn't change.
- **EK certificate validation,** the first piece of attestation: check the
  certificate the Agent already sends against TPM manufacturer CAs, and
  optionally pin its serial, as Keylime and Teleport do.
- **EK hashes at scale.** Import them from OEM platform certificates (Dell SCV,
  HPE), which bind the TPM to the server's serial number, or read them through
  the BMC with Rufio.
- **A TPM trusted on first use,** `tpm: {}` in the Hardware: the first TPM to
  answer a challenge for the Agent, within an enrollment window the Hardware
  sets, is pinned, once for the machine rather than per Workflow. The credential
  type and trust already express it; it needs the window, and a decision on who
  writes the pin.
- **ECC endorsement keys,** for TPMs without an RSA EK certificate.
