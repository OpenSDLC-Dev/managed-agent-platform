- The executor now requires `EXECUTOR_GATE_IMAGE` and `CONTROLPLANE_URL` at
  startup so `unrestricted` cloud sandboxes cannot bypass the egress gate
  when configuration is missing (#620). Helm requires Kubernetes 1.29 or newer
  and rejects an empty `executor.gateImage`. The BYOC worker is unchanged.
