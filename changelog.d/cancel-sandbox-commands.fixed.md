- Docker and Kubernetes now try to stop the running command and its process
  group when the caller cancels a sandbox operation. This also covers file
  transfers. Cleanup is time-limited and cannot run after an executor crash
  (#598). Kubernetes also discards late output after returning a timed-out
  command's result.
