# Changelog

## v0.19.0

### Experimental: Krill Link ingress

Route HTTPS for one explicitly selected app through a paired Krill Link relay. The relay passes TLS through without decrypting it; the client's Traefik terminates TLS. Ingress is off by default. Use the updated `install.sh` to install the recovery unit, then follow the operator procedure (`krill ingress start`, `krill ingress confirm`). **Settings → Updates alone does not install the recovery unit.** Use `krill ingress return` to restore stock routing before replacing or removing an active installation.

For eligible Pacer deployments, updates to a local named `/data` volume run serially: the previous writer stops before the replacement starts. A failed candidate can restore the previous image on that same volume; this does not roll back data or make incompatible schema changes safe. The experimental scope covers the tested single-app path, not arbitrary sites or browsers.

See [installed fixed application ingress](docs/internals/networking.md#installed-fixed-application-ingress) for prerequisites and limitations.
