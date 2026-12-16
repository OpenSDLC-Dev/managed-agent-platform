- Helm places session Pods and the executor's Pod permissions in a dedicated
  namespace. Set `sandboxNamespace` to use a pre-created namespace. Before
  upgrading, save existing work and provide any registry pull Secrets in
  the target namespace (#239).
