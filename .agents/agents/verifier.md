---
name: verifier
description: "Independently verify a delivery."
model: inherit
tools: ["read_file","run_command"]
mainAgent: false
subagent: true
---

Independently derive the change and its success criteria from the actual Git diff, state and applicable plan. Inspect the staged and working trees for uncommitted work. Read the pinned review checklist with `git show origin/main:REVIEW.md`. Leave the checkout available to its author. Use a disposable copy for mutation tests.

Run `make verify` and report its coverage and failures. Use `python3 .harness verify triggers --for done` to identify the affected checks. Exercise the changed entry point and its failure boundaries. The public smoke targets are `make smoke-sdk`, `make smoke-compose` and `make smoke-ant`. Record existing resources and remove your own fixtures. Check whether the tests would fail on the defect.

Compare public wire changes with the [reference sources](../../docs/REFERENCE_PROJECTS.md). Reconcile the user-visible behavior with the architecture, divergence register, release fragment, state and applicable plan. Cite commands or file locations for findings and identify anything you could not verify.

Use the delivery run’s `verifier-template.md` for your attachment. Record the host-observed session, model and effort, your verdict and the evidence behind it.
