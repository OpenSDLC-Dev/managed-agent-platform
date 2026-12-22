- Use a workspace developer credential or the Console to read a work item
  or patch its metadata. Environment keys receive 403 for those requests.
  Both can read queue statistics. Only workers can list, poll or execute work.
  When crossing versions without a shared stop check, pause dispatch and
  drain active leases. Stop all built-in workers before replacing the API
  replicas. Start workers that match the target API, then resume dispatch.
  Follow the same order on rollback.
