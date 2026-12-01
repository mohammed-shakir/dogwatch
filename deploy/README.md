# deploy

Configuration templates for the container stack: Frigate, Mosquitto, Caddy,
and the hub. Added in later milestones.

- Only templates are tracked, named `*.example`, with placeholders such as
  `<CAMERA_HOST>`. If an example address is unavoidable, use `192.0.2.x`.
- Real configuration is filled in outside the repository and kept in
  `private/`.
- Every container image is pinned to an exact version.
