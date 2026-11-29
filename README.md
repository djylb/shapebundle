# shapebundle

[![Go Reference](https://pkg.go.dev/badge/github.com/djylb/shapebundle.svg)](https://pkg.go.dev/github.com/djylb/shapebundle)
[![Go](https://github.com/djylb/shapebundle/actions/workflows/go.yml/badge.svg)](https://github.com/djylb/shapebundle/actions/workflows/go.yml)

Fetches and loads traffic shaping bundles for
[zmux](https://github.com/zmuxio/zmux-go) sessions: optional signature check,
fetch and cache, load from a directory, and compose one or more bundles into
the shaper factory, session budget, pool policy and handshake shaper zmux
takes. Parsing and candidate selection are in zmux's `shaping/bundle` package.

```sh
go get github.com/djylb/shapebundle
```

```go
f, _ := shapebundle.NewFetcher(shapebundle.FetcherConfig{URL: url, CacheDir: dir})
f.Load()
go f.Run(ctx)

p, _ := shapebundle.NewProfile(shapebundle.ProfileOptions{}, f.Current())
cfg.Shaping = p.Policy(zmux.RoleClient) // use zmux.RoleServer on the server
```

Pass the resolved local role to select `session_budget.up` on the client or
`session_budget.down` on the server. `Policy(zmux.RoleAuto)` returns nil.
Layers are tried in order for each direction. The selected budget's rate
certificate must cover all rate-limited entries used by the profile.
Every pipe uses the entry for its own carrier kind, and handshakes use the
profile's handshake shaper.

See the package documentation for details.

## License

Apache-2.0
