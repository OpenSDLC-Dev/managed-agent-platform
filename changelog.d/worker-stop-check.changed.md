- The built-in worker can now confirm a graceful stop after a tool-start
  conflict without reading the full work item. Pause dispatch and drain
  active leases. Upgrade all API replicas, then the built-in workers, before
  restricting access to individual work items. For rollback, keep dispatch
  paused and stop or downgrade every new worker before rolling back any API
  replica. Workers using the standard protocol need no change.
