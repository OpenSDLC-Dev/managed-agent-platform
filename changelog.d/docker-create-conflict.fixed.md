- When two executors create the same Docker sandbox or Gate, the second
  briefly waits for the first container to become visible and applies the same
  ownership and Gate checks as on a normal lookup (#595).
