# scripts

Helper scripts for setting up and checking the system. None yet.

- Scripts contain no real values. Hosts, addresses, and credentials come from
  the environment or from files in `private/`.
- Anything a script records about a real system (baselines, inventories, logs)
  is written to `private/`, never into the repository.
- Scripts that run on the Pi are read-only unless the exact command has been
  approved first.
