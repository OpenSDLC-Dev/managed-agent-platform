- Cloud KMS credentials can exceed the raw KMS input limit (#242). All new
  writes use envelope encryption. Existing `gcpkms:v1:` data remains readable.
  Drain and upgrade all control planes, executors and model gateways before
  resuming writes. Older versions cannot read `gcpkms:v2:` records.
