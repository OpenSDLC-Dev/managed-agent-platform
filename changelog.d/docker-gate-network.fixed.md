- The Docker executor checks the gate network at startup. Compose also checks
  the executor is attached to it. Standalone deployments can require a specific
  network ID with SANDBOX_DOCKER_GATE_NETWORK_ID.
