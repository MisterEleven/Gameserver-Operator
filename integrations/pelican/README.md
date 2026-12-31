# Pelican adapter pilot

Pilot only. Pelican v1.0.1 accepted the adapter as a standard node and provisioned one disposable Minecraft server on LOTR using its stock ServerCreationService. The durable deployment is not enabled yet. Do not register it as a general-purpose Wings replacement.

The binary at `cmd/pelican-adapter` uses in-cluster Kubernetes credentials. Provide `PILOT_NAMESPACE`, `PELICAN_NODE_TOKEN` through a Secret, and `PELICAN_BINDINGS` as a JSON map from canonical Panel server UUID to `{"name":"<GameServer name>","uid":"<GameServer UID>"}`. The pilot needs `get` and `patch` on the named GameServers only; it does not need list, create, or delete permissions. Port 8080 is plain HTTP for local tests or a trusted TLS terminator; do not expose it directly beyond the test environment.

- Start and stop set `spec.suspend` without changing the PVC. `202` acknowledges the desired state, not completed convergence.
- The state response does not claim a suspended server is offline: the operator's reported phase is not proof that the game pod has exited.
- Provisioning mode uses `PELICAN_PROVISIONING` JSON instead of static bindings. Set `PanelURL`, `NodeID`, `EggUUID`, `Template`, `StorageClass`, `AllocationIP`, and `NodePort`. It accepts one slot, a preassigned private allocation, and the fixed vanilla profile, with Start on completion enabled. It never runs Egg scripts. Use the dedicated template with `mc-health` readiness so the callback waits for a Minecraft response, rather than just an open TCP port.
- The pilot’s NodePort is not open to clients under the default-deny game ingress policy. The Panel reaches the adapter via ClusterIP. Do not expose the adapter’s HTTP port outside that test network.
- Deletion, restart, extended diagnostics, console, and stats are unsupported. Keep the pilot’s PVC and the original Minecraft world out of deletion tests.
