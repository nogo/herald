# Decisions and limits

## Decided

- Host bootstrap stays in the infrastructure script. Herald does not detect distributions, harden the host or install runtimes.
- The server holds the authoritative infrastructure repository. A push proposes, and only the operator approves.
- App pushes update only the sources that the operator approved.
- There is no notification service. The operator opens the approval page or reviews a push in a local session.
- Herald runs on fresh servers only. It does not convert a live installation or remove orphaned stacks.
- Infrastructure can opt a host-owned Podman service into digest updates. Git cannot supply its unit, mounts or hooks.
- Out of scope: more operators, automatic rollback, a fleet controller.
- Quadlet and native stacks share one network rule and one resource cap. There is no setting per stack. Add one when a real app needs it.
