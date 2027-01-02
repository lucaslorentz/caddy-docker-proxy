# Caddy-Docker-Proxy 
[![Build Status](https://dev.azure.com/lucaslorentzlara/lucaslorentzlara/_apis/build/status/lucaslorentz.caddy-docker-proxy?branchName=master)](https://dev.azure.com/lucaslorentzlara/lucaslorentzlara/_build/latest?definitionId=1) [![Go Report Card](https://goreportcard.com/badge/github.com/lucaslorentz/caddy-docker-proxy)](https://goreportcard.com/report/github.com/lucaslorentz/caddy-docker-proxy)

## Introduction
This plugin enables Caddy to be used as a reverse proxy for Docker containers via labels.

### Why?
When you run several web services in Docker on one host, they can't all listen on ports 80 and 443. A reverse proxy takes those ports and forwards each request to the right container, usually by domain name. It is also the natural place to handle TLS, so the services themselves don't need to manage certificates.

The usual approach is a separate proxy config file that you edit every time a service is added, renamed or removed. With this plugin, the routing for a service lives in that service's own labels, next to the rest of its definition. Caddy picks up the change when the container starts or stops, and gets certificates for new domains through its [automatic HTTPS](https://caddyserver.com/docs/automatic-https).

## How does it work?
The plugin scans Docker metadata, looking for labels indicating that the service or container should be served by Caddy.

Then, it generates an in-memory Caddyfile with site entries and proxies pointing to each Docker service by their DNS name or container IP.

Every time a Docker object changes, the plugin updates the Caddyfile and triggers Caddy to gracefully reload, with zero-downtime.

## Table of contents

  * [Basic usage example, using docker compose](#basic-usage-example-docker-compose)
  * [Labels to Caddyfile conversion](#labels-to-caddyfile-conversion)
    + [Tokens and arguments](#tokens-and-arguments)
    + [Ordering and isolation](#ordering-and-isolation)
    + [Sites, snippets and global options](#sites-snippets-and-global-options)
    + [Go templates](#go-templates)
  * [Template functions](#template-functions)
    + [upstreams](#upstreams)
  * [Examples](#examples)
  * [Docker configs](#docker-configs)
  * [Proxying services vs containers](#proxying-services-vs-containers)
    + [Services](#services)
    + [Containers](#containers)
  * [Execution modes](#execution-modes)
    + [Server](#server)
    + [Controller](#controller)
    + [Standalone (default)](#standalone-default)
  * [Options](#options)
  * [Docker images](#docker-images)
    + [Choosing the version numbers](#choosing-the-version-numbers)
    + [Chosing between default or alpine images](#chosing-between-default-or-alpine-images)
    + [CI images](#ci-images)
    + [ARM architecture images](#arm-architecture-images)
    + [Windows images](#windows-images)
    + [Custom images](#custom-images)
  * [Connecting to Docker Host](#connecting-to-docker-host)
  * [Volumes](#volumes)
  * [Trying it](#trying-it)
    + [With Docker Compose (`compose.yaml`)](#with-docker-compose-composeyaml)
    + [With run commands](#with-run-commands)
  * [Building it](#building-it)

## Basic usage example (Docker Compose)
```shell
$ docker network create caddy --ipv6
```

> [!NOTE]
> The `--ipv6` flag instructs Docker to assign IPv6 addresses for all containers connected to this network.
> Without this flag, Caddy (as well as any upstream services) will see Docker's gateway IP address instead of the actual client IP addresses for IPv6 clients.

`caddy/compose.yaml`
```yml
services:
  caddy:
    image: lucaslorentz/caddy-docker-proxy:ci-alpine
    ports:
      - 80:80
      - 443:443/tcp
      - 443:443/udp
    environment:
      - CADDY_INGRESS_NETWORKS=caddy
    networks:
      - caddy
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - caddy_data:/data
    restart: unless-stopped

networks:
  caddy:
    external: true

volumes:
  caddy_data: {}
```
```shell
$ docker compose up -d
```

`whoami/compose.yaml`
```yml
services:
  whoami:
    image: traefik/whoami
    networks:
      - caddy
    labels:
      caddy: whoami.example.com
      caddy.reverse_proxy: "{{upstreams 80}}"

networks:
  caddy:
    external: true
```
```shell
$ docker compose up -d
```
Now, visit `https://whoami.example.com`. The site will be served [automatically over HTTPS](https://caddyserver.com/docs/automatic-https) with a certificate issued by Let's Encrypt or ZeroSSL.
		
## Labels to Caddyfile conversion
Please first read the [Caddyfile Concepts](https://caddyserver.com/docs/caddyfile/concepts) documentation to understand the structure of a Caddyfile.

Any label prefixed with `caddy` will be converted into a Caddyfile config, following these rules:

### Tokens and arguments

Keys are the directive name, and values are whitespace separated arguments:
```
caddy.directive: arg1 arg2
↓
{
	directive arg1 arg2
}
```

If you need whitespace or line-breaks inside one of the arguments, use double-quotes or backticks around it:
```
caddy.respond: / "Hello World" 200
↓
{
	respond / "Hello World" 200
}
```
```
caddy.respond: / `Hello\nWorld` 200
↓
{
	respond / `Hello
World` 200
}
```
```
caddy.respond: |
	/ `Hello
	World` 200
↓
{
	respond / `Hello
World` 200
}
```

Dots represent nesting, and grouping is done automatically:
```
caddy.directive: argA  
caddy.directive.subdirA: valueA  
caddy.directive.subdirB: valueB1 valueB2
↓
{
	directive argA {  
		subdirA valueA  
		subdirB valueB1 valueB2  
	}
}
```

Arguments for the parent directive are optional (e.g. no arguments to `directive`, setting subdirective `subdirA` directly):
```
caddy.directive.subdirA: valueA
↓
{
	directive {
		subdirA valueA
	}
}
```

Labels with empty values generate a directive without any arguments:
```
caddy.directive:
↓
{
	directive
}
```

### Ordering and isolation

Be aware that directives are subject to be sorted according to the default [directive order](https://caddyserver.com/docs/caddyfile/directives#directive-order) defined by Caddy, when the Caddyfile is parsed (after the Caddyfile is generated from labels).

[Directives](https://caddyserver.com/docs/caddyfile/directives) from labels are ordered alphabetically by default:
```
caddy.bbb: value
caddy.aaa: value
↓
{
	aaa value 
	bbb value
}
```

Suffix _&lt;number&gt; isolates directives that otherwise would be grouped:
```
caddy.route_0.a: value
caddy.route_1.b: value
↓
{
	route {
		a value
	}
	route {
		b value
	}
}
```

Prefix &lt;number&gt;_ isolates directives but also defines a custom ordering for directives (mainly relevant within [`route`](https://caddyserver.com/docs/caddyfile/directives/route) blocks), and directives without order prefix will go last:
```
caddy.1_bbb: value
caddy.2_aaa: value
caddy.3_aaa: value
↓
{
	bbb value
	aaa value
	aaa value
}
```

### Sites, snippets and global options

A label `caddy` creates a [site block](https://caddyserver.com/docs/caddyfile/concepts):
```
caddy: example.com
caddy.respond: "Hello World" 200
↓
example.com {
	respond "Hello World" 200
}
```

Or a [snippet](https://caddyserver.com/docs/caddyfile/concepts#snippets):
```
caddy: (encode)
caddy.encode: zstd gzip
↓
(encode) {
	encode zstd gzip
}
```

It's also possible to isolate Caddy configurations using suffix _&lt;number&gt;:
```
caddy_0: (snippet)
caddy_0.tls: internal
caddy_1: site-a.com
caddy_1.import: snippet
caddy_2: site-b.com
caddy_2.import: snippet
↓
(snippet) {
	tls internal
}
site_a {
	import snippet
}
site_b {
	import snippet
}
```

[Global options](https://caddyserver.com/docs/caddyfile/options) can be defined by not setting any value for `caddy`. They can be set in any container/service, including caddy-docker-proxy itself. [Here is an example](examples/standalone.yaml#L19)
```
caddy.email: you@example.com
↓
{
	email you@example.com
}
```

[Named matchers](https://caddyserver.com/docs/caddyfile/matchers#named-matchers) can be created using `@` inside labels:
```
caddy: localhost
caddy.@match.path: /sourcepath /sourcepath/*
caddy.reverse_proxy: @match localhost:6001
↓
localhost {
	@match {
		path /sourcepath /sourcepath/*
	}
	reverse_proxy @match localhost:6001
}
```

### Go templates

[Golang templates](https://golang.org/pkg/text/template/) can be used inside label values to increase flexibility. From templates, you have access to current Docker resource information. But, keep in mind that the structure that describes a Docker container is different from a service.

While you can access a service name like this:
```
caddy.respond: /info "{{.Spec.Name}}"
↓
respond /info "myservice"
```

The equivalent to access a container name would be:
```
caddy.respond: /info "{{index .Names 0}}"
↓
respond /info "mycontainer"
```

Sometimes it's not possible to have labels with empty values, like when using some UI to manage Docker. If that's the case, you can also use our support for go lang templates to generate empty labels.
```
caddy.directive: {{""}}
↓
directive
```

## Template functions

The following functions are available for use inside templates:

### upstreams

Returns all addresses for the current Docker resource separated by whitespace.

For services, that would be the service DNS name when **proxy-service-tasks** is **false**, or all running tasks IPs when **proxy-service-tasks** is **true**.

For containers, that would be the container IPs. The IPv6 address is used only for containers without an IPv4 address.

Only containers/services that are connected to Caddy ingress networks are used.

:warning: caddy docker proxy does a best effort to automatically detect what are the ingress networks. But that logic fails on some scenarios: [#207](https://github.com/lucaslorentz/caddy-docker-proxy/issues/207). To have a more resilient solution, you can manually configure Caddy ingress network using CLI option `ingress-networks`, environment variable `CADDY_INGRESS_NETWORKS`. You can also specify the ingress network per container/service by adding to it a label `caddy_ingress_network` with the network name.

Usage: `upstreams [http|https] [port]`  

Examples:
```
caddy.reverse_proxy: {{upstreams}}
↓
reverse_proxy 192.168.0.1 192.168.0.2
```
```
caddy.reverse_proxy: {{upstreams https}}
↓
reverse_proxy https://192.168.0.1 https://192.168.0.2
```
```
caddy.reverse_proxy: {{upstreams 8080}}
↓
reverse_proxy 192.168.0.1:8080 192.168.0.2:8080
```
```
caddy.reverse_proxy: {{upstreams http 8080}}
↓
reverse_proxy http://192.168.0.1:8080 http://192.168.0.2:8080
```

:warning: Be carefull with quotes around upstreams. Quotes should only be added when using yaml. 
```
caddy.reverse_proxy: "{{upstreams}}"
↓
reverse_proxy "192.168.0.1 192.168.0.2"
```

### lowestExposedPort

Returns the lowest TCP port exposed by the current container (`EXPOSE` in the image, or `--expose`/`expose:` at runtime). It is meant to be used as the port argument of `upstreams`, so the port doesn't need to be hardcoded in the label.

Only available for containers. For swarm services it fails with an error, and the port must be specified explicitly.

Examples:
```
caddy.reverse_proxy: {{upstreams lowestExposedPort}}
↓
reverse_proxy 192.168.0.1:8080 192.168.0.2:8080
```
```
caddy.reverse_proxy: {{upstreams https lowestExposedPort}}
↓
reverse_proxy https://192.168.0.1:8443 https://192.168.0.2:8443
```

When the container exposes more than one TCP port, the lowest one is used. If it's not the right one, specify the port explicitly.

## Examples
Proxying all requests to a domain to the container
```yml
caddy: example.com
caddy.reverse_proxy: {{upstreams}}
```

Proxying all requests to a domain to a subpath in the container
```yml
caddy: example.com
caddy.rewrite: * /target{path}
caddy.reverse_proxy: {{upstreams}}
```

Proxying requests matching a path
```yml
caddy: example.com
caddy.handle: /source/*
caddy.handle.0_reverse_proxy: {{upstreams}}
```

Proxying requests matching a path, while stripping that path prefix
```yml
caddy: example.com
caddy.handle_path: /source/*
caddy.handle_path.0_reverse_proxy: {{upstreams}}
```

Proxying requests matching a path, rewriting to different path prefix
```yml
caddy: example.com
caddy.handle_path: /source/*
caddy.handle_path.0_rewrite: * /target{uri}
caddy.handle_path.1_reverse_proxy: {{upstreams}}
```

Proxying all websocket requests, and all requests to `/api*`, to the container
```yml
caddy: example.com
caddy.@ws.0_header: Connection *Upgrade*
caddy.@ws.1_header: Upgrade websocket
caddy.0_reverse_proxy: @ws {{upstreams}}
caddy.1_reverse_proxy: /api* {{upstreams}}
```

Proxying multiple domains, with certificates for each
```yml
caddy: example.com, example.org, www.example.com, www.example.org
caddy.reverse_proxy: {{upstreams}}
```

Redirecting
```yml
caddy: example.com
caddy.redir_0: /favicon.ico  /alternative/icon.ico 302
caddy.redir_1: /photo.png    /updated-photo.png    302
```

**More community-maintained examples are available in the [Wiki](https://github.com/lucaslorentz/caddy-docker-proxy/wiki).**

## Docker configs

> Note: This is for Docker Swarm only. Alternatively, use `CADDY_DOCKER_CADDYFILE_PATH` or `-caddyfile-path`

You can also add raw text to your Caddyfile using Docker configs. Just add Caddy label prefix to your configs and the whole config content will be inserted at the beginning of the generated Caddyfile, outside any server blocks.

[Here is an example](examples/standalone.yaml#L4)

## Proxying services vs containers
Caddy docker proxy is able to proxy to swarm services or raw containers. Both features are always enabled, and what will differentiate the proxy target is where you define your labels.

### Services
To proxy swarm services, labels should be defined at service level. With your `compose.yaml`, labels should be _inside_ `deploy`, like:
```yml
services:
  foo:
    deploy: # <-- labels should be _inside_ `deploy`
      labels:
        caddy: service.example.com
        caddy.reverse_proxy: {{upstreams}}
```

Caddy will use service DNS name as target or all service tasks IPs, depending on configuration **proxy-service-tasks**.

### Containers
To proxy containers, labels should be defined at container level. With your `compose.yaml`, labels should be _outside_ `deploy`, like:
```yml
services:
  foo:
    labels:
      caddy: service.example.com
      caddy.reverse_proxy: {{upstreams}}
```

## Execution modes

Each caddy docker proxy instance can be executed in one of the following modes.

### Server

Acts as a proxy to your Docker resources. The server starts without any configuration, and will not serve anything until it is configured by a "controller".

In order to make a server discoverable and configurable by controllers, you need to mark it with label `caddy_controlled_server` (or `<prefix>_controlled_server` when using a custom label prefix) and define the controller network via CLI option `controller-network` or environment variable `CADDY_CONTROLLER_NETWORK`.

Server instances doesn't need access to Docker host socket and you can run it in manager or worker nodes.

[Configuration example](examples/distributed.yaml#L5)

### Controller

Controller monitors your Docker cluster, generates Caddy configuration, and pushes it to all servers it finds in your Docker cluster.

When controller instances are connected to more than one network, it is also necessary to define the controller network via CLI option `controller-network` or environment variable `CADDY_CONTROLLER_NETWORK`.

Controller instances require access to Docker host socket.

A single controller instance can configure all server instances in your cluster.

**:warning: Controller mode requires server nodes to serve traffic.**

[Configuration example](examples/distributed.yaml#L21)

### Standalone (default)

This mode executes a controller and a server in the same instance and doesn't require additional configuration.

[Configuration example](examples/standalone.yaml#L11)

## Options

This plugin extends Caddy's CLI with the `caddy docker-proxy` command. Each option below can be configured either as a CLI flag or via its corresponding environment variable — use whichever fits your deployment.

Run `caddy help docker-proxy` to see the raw flag output.

| CLI flag | Env var | Description |
|---|---|---|
| `--mode` | `CADDY_DOCKER_MODE` | Which mode to run: `standalone` \| `controller` \| `server`.<br>**Default:** `standalone` |
| `--docker-sockets` | `CADDY_DOCKER_SOCKETS` | Comma-separated Docker sockets. Caddy does not start if one does not answer (see `--start-with-unreachable-sockets`). A socket that stops answering later is skipped: its sites (containers, services and configs) are left out of the Caddyfile, which is logged once, and taken in again once it answers; each socket is checked before every update.<br>**Default:** `DOCKER_HOST` or the default socket |
| `--start-with-unreachable-sockets` | `CADDY_DOCKER_START_WITH_UNREACHABLE_SOCKETS` | Start even if Docker sockets do not answer (a remote host still booting, say): they are skipped until they answer, as above.<br>**Default:** `false` |
| `--docker-certs-path` | `CADDY_DOCKER_CERTS_PATH` | Comma-separated cert paths (one per socket; leave entry empty for sockets without certs) |
| `--docker-apis-version` | `CADDY_DOCKER_APIS_VERSION` | Comma-separated API versions (one per socket) |
| `--controller-network` | `CADDY_CONTROLLER_NETWORK` | Network allowed to configure the Caddy server, in CIDR (e.g. `10.200.200.0/24`) |
| `--ingress-networks` | `CADDY_INGRESS_NETWORKS` | Comma-separated ingress networks connecting Caddy to containers.<br>**Default:** networks attached to the controller container |
| `--caddyfile-path` | `CADDY_DOCKER_CADDYFILE_PATH` | Path to a base Caddyfile that will be extended with Docker sites.<br>A relative `import` path resolves from the working directory (`/` in the Linux images), not from the base Caddyfile's folder. Use absolute paths. |
| `--envfile` | `CADDY_DOCKER_ENVFILE` | Path to an env file (`KEY=VALUE`) loaded into the Caddy process |
| `--label-prefix` | `CADDY_DOCKER_LABEL_PREFIX` | Prefix for Docker labels.<br>**Default:** `caddy` |
| `--proxy-service-tasks` | `CADDY_DOCKER_PROXY_SERVICE_TASKS` | Proxy to service tasks instead of the service load balancer.<br>**Default:** `true` |
| `--process-caddyfile` | `CADDY_DOCKER_PROCESS_CADDYFILE` | Process the Caddyfile before loading, removing invalid servers.<br>**Default:** `true` |
| `--scan-stopped-containers` | `CADDY_DOCKER_SCAN_STOPPED_CONTAINERS` | Scan stopped containers and use their labels.<br>**Default:** `false` |
| `--polling-interval` | `CADDY_DOCKER_POLLING_INTERVAL` | Interval to manually check Docker for a new Caddyfile.<br>**Default:** `30s` |
| `--event-throttle-interval` | `CADDY_DOCKER_EVENT_THROTTLE_INTERVAL` | Interval to throttle Caddyfile updates triggered by Docker events.<br>**Default:** `100ms` |
| `--log-level` | `CADDY_DOCKER_LOG_LEVEL` | Log level: `DEBUG` \| `INFO` \| `WARN` \| `ERROR`. Empty keeps Caddy's default |
| `--log-format` | `CADDY_DOCKER_LOG_FORMAT` | Log format: `console` \| `json`. Empty keeps Caddy's default |
| `--pidfile` | `CADDY_DOCKER_PIDFILE` | Path to write the process ID to, like `caddy run --pidfile`. Removed on a clean exit (SIGINT/SIGTERM or the admin `/stop`) |
| _(env only)_ | `CADDY_ADMIN` | Override Caddy's admin listen address, or `off` to disable the admin API. Enabled by default on `localhost:2019` (Caddy's default), which health checks and `/metrics` can rely on. The [`admin` global option](https://caddyserver.com/docs/caddyfile/options) via labels (e.g. `caddy.admin: off`) is also respected |
| _(env only)_ | `CADDY_DOCKER_NO_SCOPE` | Disable Docker event scope filter (useful for Podman).<br>**Default:** `false` |

Check the **examples** folder to see how to set them in a Docker Compose file.

## Viewing the generated Caddyfile

The generated Caddyfile is automatically saved to `Caddyfile.autosave` inside Caddy's config directory whenever it changes. The full path is logged at startup and depends on the environment (typically `/config/caddy/Caddyfile.autosave` in Docker). To print the file on the host for a container named `caddy`, run:

```sh
docker cp caddy:/config/caddy/Caddyfile.autosave - | tar -xOf -
```

## Docker images
Docker images are available at Docker hub:
https://hub.docker.com/r/lucaslorentz/caddy-docker-proxy/

### Choosing the version numbers
The safest approach is to use a full version numbers like 0.1.3.
That way you lock to a specific build version that works well for you.

But you can also use partial version numbers like 0.1. That means you will receive the most recent 0.1.x image. You will automatically receive updates without breaking changes.

### Chosing between default or alpine images
Our default images are very small and safe because they only contain Caddy executable.
But they're also quite hard to troubleshoot because they don't have shell or any other Linux utilities like curl or dig.

The alpine images variant are based on the Linux Alpine image, a very small Linux distribution with shell and basic utilities tools. Use `-alpine` images if you want to trade security and small size for a better troubleshooting experience.

### CI images
Images with the `ci` tag suffix means they were automatically generated by automated builds.
CI images reflect the current state of master branch and their stability is not guaranteed.
You may use CI images if you want to help testing the latest features before they're officially released.

### ARM architecture images
Currently we provide linux x86_64 images by default.

You can also find images for other architectures like `arm32v6` images that can be used on Raspberry Pi.

### Windows images
We recently introduced experimental windows containers images with the tag suffix `nanoserver-ltsc2022`.

Be aware that this needs to be tested further.

This is an example of how to mount the windows Docker pipe using CLI:
```shell
$ docker run --rm -it -v //./pipe/docker_engine://./pipe/docker_engine lucaslorentz/caddy-docker-proxy:ci-nanoserver-ltsc2022
```

### Custom images
If you need additional Caddy plugins, or need to use a specific version of Caddy, then you may use the `builder` variant of the [official Caddy Docker image](https://hub.docker.com/_/caddy) to make your own `Dockerfile`.

The main difference from the instructions on the official image is that you must override `CMD` to have the container run using the `caddy docker-proxy` command provided by this plugin.

```Dockerfile
ARG CADDY_VERSION=2.6.1
FROM caddy:${CADDY_VERSION}-builder AS builder

RUN xcaddy build \
    --with github.com/lucaslorentz/caddy-docker-proxy/v2 \
    --with <additional-plugins>

FROM caddy:${CADDY_VERSION}-alpine

COPY --from=builder /usr/bin/caddy /usr/bin/caddy

CMD ["caddy", "docker-proxy"]
```

## Connecting to Docker Host
The default connection to Docker host varies per platform:
* At Unix: `unix:///var/run/docker.sock`
* At Windows: `npipe:////./pipe/docker_engine`

You can modify Docker connection using the following environment variables:

* **DOCKER_HOST**: to set the URL to the Docker server.
* **DOCKER_API_VERSION**: to set the version of the API to reach, leave empty for latest.
* **DOCKER_CERT_PATH**: to load the TLS certificates from.
* **DOCKER_TLS_VERIFY**: to enable or disable TLS verification; off by default.

## Volumes
On a production Docker swarm cluster, it's **very important** to store Caddy folder on persistent storage. Otherwise Caddy will re-issue certificates every time it is restarted, exceeding Let's Encrypt's quota.

To do that, map a persistent Docker volume to `/data` folder.

For resilient production deployments, use multiple Caddy replicas and map `/data` folder to a volume that supports multiple mounts, like Network File Sharing Docker volumes plugins.

Multiple Caddy instances automatically orchestrate certificate issuing between themselves when sharing `/data` folder.

## Trying it

### With Docker Compose (`compose.yaml`)

Clone this repository.

Deploy the compose file to swarm cluster:
```
$ docker stack deploy -c examples/standalone.yaml caddy-docker-demo
```

Wait a bit for services to startup...

Now you can access each service/container using different URLs
```
$ curl -k --resolve whoami0.example.com:443:127.0.0.1 https://whoami0.example.com
$ curl -k --resolve whoami1.example.com:443:127.0.0.1 https://whoami1.example.com
$ curl -k --resolve whoami2.example.com:443:127.0.0.1 https://whoami2.example.com
$ curl -k --resolve whoami3.example.com:443:127.0.0.1 https://whoami3.example.com
$ curl -k --resolve config.example.com:443:127.0.0.1 https://config.example.com
$ curl -k --resolve echo0.example.com:443:127.0.0.1 https://echo0.example.com/sourcepath/something
```

After testing, delete the demo stack:
```
$ docker stack rm caddy-docker-demo
```

### With run commands

```
$ docker run --name caddy -d -p 443:443 -v /var/run/docker.sock:/var/run/docker.sock lucaslorentz/caddy-docker-proxy:ci-alpine

$ docker run --name whoami0 -d -l caddy=whoami0.example.com -l "caddy.reverse_proxy={{upstreams 80}}" -l caddy.tls=internal traefik/whoami

$ docker run --name whoami1 -d -l caddy=whoami1.example.com -l "caddy.reverse_proxy={{upstreams 80}}" -l caddy.tls=internal traefik/whoami

$ curl -k --resolve whoami0.example.com:443:127.0.0.1 https://whoami0.example.com
$ curl -k --resolve whoami1.example.com:443:127.0.0.1 https://whoami1.example.com

$ docker rm -f caddy whoami0 whoami1
```

## Building it

You can build Caddy using [xcaddy](https://github.com/caddyserver/xcaddy) or [caddy docker builder](https://hub.docker.com/_/caddy).

Use module name **github.com/lucaslorentz/caddy-docker-proxy/v2** to add this plugin to your build.
