# Networks

## Cross-node networks

To connect stacks across nodes, give them a network with `driver: drover` and the same `name`.

```yaml
x-drover:
  placement: {mode: singleton, nodes: [n1, n2]}
services:
  dozzle:
    networks: [default, mon]
    environment:
      DOZZLE_REMOTE_AGENT: agent.dozzle-agent.n2.drover:7007
networks:
  mon:
    name: mon
    driver: drover
```

Containers on the same Drover network can reach each other on every port, across nodes. Drover blocks traffic between these networks. For outbound access, also attach the service to a network such as `default`. A drover network cannot set `external`, `driver_opts`, `ipam` or `enable_ipv6`.

Drover creates the Docker networks on each node running a stack that declares them, and removes them once no stack declares them and no container uses them. Plain `docker compose` uses the networks Drover created, with a warning that they were not created by Compose. A drover network created by Compose itself is refused.

## Name resolution

Names resolve as `<service>.<stack>.drover`, or `<service>.<stack>.<node>.drover` for one node of an each or global stack. Without a node, such a stack answers with the local containers when it runs on this node and with every node's containers otherwise.

`<service>.<stack>.all.drover` answers with the distinct addresses of running containers on every reachable placement node, including the local node. This is for clients that send a request to every address, such as Hookmux. If a node cannot be reached, Drover answers with the addresses it can obtain and logs the failure. Answers are cached for five seconds.

DNS returns the service's Drover network addresses. Access still depends on the firewall.

Drover answers through a systemd-resolved hook at `/run/systemd/resolve.hook/drover`. Docker's embedded DNS forwards names it does not know to the host's resolver, so containers created by plain `docker compose` or other tools resolve drover names too. This needs systemd-resolved; see [Host requirements](installation.md#host-requirements).

## Addressing

Each network has a /16 of the container range, and each node a /24 of that, numbered in the state.

The network plugin, `drover plugin`, serves Docker's network and IPAM driver APIs on `/run/docker/plugins/drover.sock`. It attaches each container through a veth pair with a host route to its address and records its endpoints in `network.json` in the state directory.

## WireGuard mesh

While any stack declares a drover network, each daemon keeps a WireGuard interface with a peer for every member, using peers' tailscale addresses as endpoints, and routes each peer's container blocks to it. Its private key is `wireguard.key` in the state directory. A node's mesh address is the low 22 bits of its tailscale IPv4 address within the mesh network.

The nftables table `drover` forwards container traffic only within one network's subnet; when Docker uses iptables, a rule in `DOCKER-USER` accepts it. It also drops tailscaled's own packets (fwmark `0x80000/0xff0000`) leaving through the WireGuard interface, so tailscale does not use the mesh as a path to a peer.

The interface, port and address ranges are set under `wireguard` in [`config.yml`](configuration.md#configyml).

The interface, firewall and networks are removed when no stack declares a drover network. Mesh and network failures are sent to the [notify webhook](monitoring.md).

## Diagnostics

`drover networks [--node NODE] [--brief]` reports, for every node or one of them:

- Each Docker network with its driver, subnet, stacks and connected containers with their addresses, including stopped containers. A container that uses another's network namespace is listed on that container's networks.
- The ports published on the node's addresses. Ports a container opens with `network_mode: host` are not known to Docker and are not listed.
- Each member's WireGuard tunnel to every other member, with its endpoint, last handshake and traffic.
- Whether each member gets a ping reply from every other over the mesh, and each node on a drover network from every running container on it, on any node.

`drover stack STACK networks` reports the networks STACK uses, its published ports and its containers' checks. `--brief` leaves out the pings.

A network's state is `current` when a stack on that node declares it, `leftover` when only a stack on other nodes does, `orphan` when it belongs to a Compose project that is not registered, `builtin` for Docker's own, and otherwise `unmanaged`.

### Removing networks

`drover node NODE network NAME remove` removes a `leftover`, `orphan` or `unmanaged` network from NODE. It is refused while any container, running or stopped, is attached. The networks page of the web dashboard offers the same action.

### Warnings

`drover networks` warns about:

- A drover network that is missing on a node, or has the wrong driver or subnet.
- A running container that is not connected to a network its service declares.
- Another Docker network whose subnet overlaps the mesh or container range.
- A missing or stopped mesh interface, or a member that is not configured as a peer.

A failed check gives the reason: `no reply` means the pings were sent and not answered, and `required key not available` that WireGuard has no peer for the address. The pings leave from the network's gateway address on the node, so they take the same path through the mesh and firewall as traffic from its containers. They do not show whether a service listens on its port, and a container that drops ICMP shows `no reply` although it is reachable.
