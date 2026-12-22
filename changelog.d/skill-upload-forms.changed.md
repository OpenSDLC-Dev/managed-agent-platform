- Skills and versions accept a standalone SKILL.md and use the manifest
  name when it differs from the directory. Name a single archive with the
  .zip or .skill extension. FIFO manifests install as regular files.
  Upgrade all executors and built-in workers before publishing a skill with
  a FIFO manifest. Keep these runtimes in place while such versions are in
  use. Each live sandbox refreshes its installed skills once on upgrade.
