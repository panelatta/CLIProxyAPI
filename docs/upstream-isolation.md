# Upstream isolation

By default every credential that publishes a model serves it, so two providers with the same model name are used in rotation. Upstream isolation gives each provider its own client key or its own URL. One request uses exactly one upstream: it is never retried on, or balanced across, another one.

## Configuration

Give each `api-keys` group an `upstream-id`, then list the IDs a client key may use in `allowed-upstreams`:

```yaml
access:
  api-keys:
    - api-key: "everyday-key"                  # shared pool only: OAuth accounts and "default" groups
    - api-key: "deepseek-key"
      allowed-upstreams: [deepseek]            # the plain /v1 URLs use deepseek
    - api-key: "all-key"
      allowed-upstreams: [default, deepseek, another]

api-keys:
  claude:
    - name: deepseek
      upstream-id: deepseek
      base-url: "https://api.deepseek.example/anthropic"
      models: [{name: deepseek-model, alias: claude-sonnet-4-6}]
      keys: [{api-key: "upstream-key-1"}]
    - name: another
      upstream-id: another
      base-url: "https://another.example"
      keys: [{api-key: "upstream-key-2"}]
```

To add a provider later, add one group with a new ID and allow the ID on a client key. No extra instance or port is needed.

- `upstream-id` works in every `api-keys` family. It is set on the group; outside `openai-compatibility` a single entry of `keys` may override it. IDs have up to 64 letters, digits, `-` and `_`, start with a letter or digit, and are not case-sensitive.
- `default` is reserved for the shared pool. OAuth, file and plugin credentials always belong to it and cannot be given another ID.
- A key without `allowed-upstreams` uses only the shared pool, the same as `[default]`.
- Several groups may share an ID to form one pool if their `base-url` hosts are the same.

## Selecting the upstream

| Base URL | Upstream |
| --- | --- |
| `https://cpa.example` | The first one in the key's `allowed-upstreams` |
| `https://cpa.example/u/<upstream-id>` | The named one, if the key allows it |

`/u/<upstream-id>` is followed by the usual path, for example `/u/deepseek/v1/messages`. The URL does not grant access; the key does. A forbidden ID and an unknown ID get the same `403 upstream_not_allowed`.

Requests for an upstream other than `default`, and all `/u/` URLs, are limited to:

- `POST /v1/messages`, `/v1/messages/count_tokens`, `/v1/chat/completions` and `/v1/responses`
- `GET /v1/models` and `/v1/models/<id>`

WebSocket, images, video, files, realtime, Gemini-format and plugin routes stay available to the shared pool only. `/v1/tunnel` is not affected because it relays packets between a user's own devices and uses no upstream. The model list contains only what the selected upstream publishes, and any other model is answered like an unknown one. If a name is published by several upstreams, its metadata comes from the global catalog. Do not rely on `auto` with an isolated upstream.

## Enabling it on an existing server

Isolation turns on for the whole server as soon as one group has an `upstream-id`, or one key has `allowed-upstreams`, other than `default`. From then on an `api-keys` group **without** an `upstream-id` serves nobody, so that a forgotten group cannot leak into the shared pool. Set `upstream-id: default` on each group that should stay shared. OAuth accounts need no change.

Settings that cannot work fail closed and are logged with an `upstream isolation:` warning at startup and after a reload:

- a group without an ID, with an invalid ID, or with an ID that another group uses for a different host;
- a key whose list is empty, contains an invalid ID, or differs between two entries of the same key;
- a key that allows an ID no usable group has.

## Limits

- **Logs.** Request logs show the path after `/u/<upstream-id>` has been removed.
- **Management API.** Edit these fields in the configuration file or with `/v8/management/config`. `/v0/management` clients that do not know them keep working: the server restores the values they leave out when they replace a list or patch an entry. Consequently these fields cannot be cleared through `/v0/management`. If the file has an error that prevents reading them back, the write is refused. If a group is deleted and added again there, set its `upstream-id` again.
- **Downgrades.** Restore the previous configuration together with the previous binary. Versions without this feature refuse to start with `upstream-id` on most groups, but silently ignore it on `openai-compatibility` groups and ignore `allowed-upstreams` on keys. Giving providers distinct model aliases and setting `allowed-providers` on their keys limits the effect.
- **Home.** While Home dispatches credentials, only the shared pool is available.
- **Scope.** All upstreams share one process and one configuration file. Use separate instances if they must not share a host or administrators.
