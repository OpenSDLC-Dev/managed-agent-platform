- The built-in worker can now confirm a graceful stop after a tool-start
  conflict without reading the full work item. Drain active leases, upgrade
  all API replicas, then upgrade built-in workers before restricting access
  to individual work items. Workers using the standard protocol need no change.
