- Cloud executor replicas check that they share one Docker daemon or one
  Kubernetes sandbox namespace before taking work. Stop older executors
  before upgrading (#28).
