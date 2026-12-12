# sandswap-adapter

Serves the [execd API](../../specs/execd-api.yaml) for [Sandswap](https://github.com/ChaoyiHuang/sandswap) sandboxes by translating it to the Sandswap gateway agent API. Sandswap tinyVMs are time-shared across sandboxes and run no execd, so the data plane lives outside the VM in this component; the lifecycle server addresses it through `GET /sandboxes/{id}/endpoints/44772`.

- Design and capability boundaries: [Sandswap architecture](../../docs/architecture/sandswap/)
- Setup and usage: [Sandswap guide](../../docs/guides/sandswap)
- Development: [DEVELOPMENT.md](DEVELOPMENT.md)

```bash
make build
./bin/sandswap-adapter --agent-api-url http://sandswap.local:3000 \
  --agent-api-key-file /etc/opensandbox/sandswap-agent-key \
  --auth-key-ring-file /etc/opensandbox/execd-keys.json
```
