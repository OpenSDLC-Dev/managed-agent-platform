- A self-hosted worker that loses a tool reply now pauses the affected thread
  until the user sends a new message. The built-in worker records individual
  starts. Stock workers keep their existing protocol (#396).
  Drain leases, apply migration 0081 and replace all control-plane replicas
  before enabling the new worker. Drain leases again before rollback.
