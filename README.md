# shapebundle

**Fetches, verifies, caches and loads shaping bundles and turns them into the settings of a [zmux](https://github.com/zmuxio/zmux-go) session.**

Use it when:

- your program gets its bundles from an HTTP server and has to keep them current;
- the bundles are files in a directory;
- several bundles are to be combined in a fixed order.

It is not for creating bundles, and of no use without zmux. The format itself is in zmux's `shaping/bundle` package.

- A fetched bundle can be tied to an Ed25519 public key.
- The last good bundle is kept on disk and used until a newer one arrives.
- Two orders for several bundles: by default the first bundle with an entry for the carrier kind, or with a default entry, decides. With `ByKind` an entry for the kind goes before every default entry.

```sh
go get github.com/djylb/shapebundle
```

Requires Go 1.27.

## Fetch and use a bundle

```go
f, err := shapebundle.NewFetcher(shapebundle.FetcherConfig{
	URL:       url,
	PublicKey: pub,
	CacheDir:  dir,
})
if err != nil {
	return err
}
if _, err = f.Refresh(ctx); err != nil {
	return err
}
p, err := shapebundle.NewProfile(shapebundle.ProfileOptions{}, f.Current())
if err != nil {
	return err
}
cfg := zmux.Config{Shaping: zmux.ShapingConfig{Shaper: p.Policy(zmux.RoleClient)}}
```

`Load` reads the cache at the start, and `Run` keeps the bundle current until its context ends.

## Good to know

- Give `Policy` the role of the local side, `zmux.RoleClient` or `zmux.RoleServer`. For `zmux.RoleAuto` it returns nil.
- A profile does not change. Build a new one from `Current` after a new bundle arrived.
- `LoadDir` loads the files of a directory in the order of their names.

See the [API reference](https://pkg.go.dev/github.com/djylb/shapebundle) for the rest.

## License

[Apache-2.0](LICENSE)
