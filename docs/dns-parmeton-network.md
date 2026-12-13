# PMN DNS setup

This example uses Cloudflare authoritative DNS for `parmeton-network.com` and a single PMN host. Set both A records to the public IPv4 address of your deployment.

| Cloudflare name | Type | Origin | Proxy |
| --- | --- | --- | --- |
| `pool` | `A` | `<PMN_SERVER_IPV4>` | Proxied |
| `stratum` | `A` | `<PMN_SERVER_IPV4>` | DNS only |

The public website is planned at `https://pool.parmeton-network.com`. Configure the origin certificate and verify HTTPS in Cloudflare Full (strict) mode before serving the site. [Cloudflare Full (strict)](https://developers.cloudflare.com/ssl/origin-configuration/ssl-modes/full-strict/)

After deployment, rigs will connect to `stratum+ssl://stratum.parmeton-network.com:5555`. The direct DNS record lets clients reach the TLS-enabled TCP listener on that port. Use a certificate that the miners trust for `stratum.parmeton-network.com`. You can obtain it ahead of deployment using DNS-01. [Cloudflare proxy limits](https://developers.cloudflare.com/dns/proxy-status/limitations/) · [Keryx bridge TLS](stratum-tls.md) · [DNS-01 challenge](https://letsencrypt.org/docs/challenge-types/#dns-01-challenge)

Scope DNS changes to the PMN subdomains. Preserve the existing apex, `www`, other sites and Hostinger mail records.

## Verify the deployed endpoints

```sh
dig +noall +answer pool.parmeton-network.com A
dig +noall +answer stratum.parmeton-network.com A
curl -fsSI https://pool.parmeton-network.com/
openssl s_client -connect stratum.parmeton-network.com:5555 \
  -servername stratum.parmeton-network.com \
  -verify_hostname stratum.parmeton-network.com -verify_return_error </dev/null
```

The proxied web record returns Cloudflare addresses. The Stratum record returns the PMN host's IP address. If PMN moves to another host, verify Stratum there and isolate the old service before changing the target. Allow for DNS caching and rig reconnections. Restore PostgreSQL and the bridge state using the deployment procedure. [Cloudflare TTLs](https://developers.cloudflare.com/dns/manage-dns-records/reference/ttl/) · [Single-server deployment](single-server.md#network-and-backups)
