# Easy Proxies TypeScript SDK

Lightweight SDK for other projects to fetch and test proxies from a running Easy Proxies instance.

## Install

Use Node.js 18 or later. Build the SDK from this repository before installing it in another project:

```bash
cd /path/to/easy_proxies/sdk/typescript
npm ci
npm run build
# Then, from the consuming project:
npm install /path/to/easy_proxies/sdk/typescript
```

## Basic Usage

```ts
import { EasyProxiesClient } from '@easy-proxies/sdk'

const client = new EasyProxiesClient({
  baseUrl: 'http://127.0.0.1:9091',
})

const proxies = await client.getProxyUrls({
  region: 'jp',
  mode: 'multi-port',
  count: 5,
})

console.log(`Found ${proxies.length} proxy entries`)
```

Results are masked by default. To make requests through a returned endpoint, configure proxy support in your HTTP client. If the proxy requires authentication, use `reveal: true` with the appropriate management credential and keep the returned URL out of logs.

## Structured Entries

```ts
const entries = await client.getProxyEntries({
  region: 'hk',
  mode: 'multi-port',
  count: 10,
})

for (const entry of entries) {
  console.log(entry.node_name)
}
```

## Quality Cache

```ts
const cf = await client.getCloudflareCache()
const reputation = await client.getReputationCache()

console.log(cf.count, reputation.count)
```

## Trigger Scans

```ts
await client.checkCloudflare({
  region: 'all',
  count: 500,
  includeUnavailable: true,
})

await client.checkReputation({
  region: 'all',
  count: 500,
  includeUnavailable: true,
})
```

## Management Authentication

For automation, pass a configured `management.api_keys` key. No login call is needed:

```ts
const client = new EasyProxiesClient({
  baseUrl: 'http://127.0.0.1:9091',
  apiKey: process.env.EASY_PROXIES_API_KEY,
})

const nodes = await client.getNodes()
```

Use a `read` key for node status and masked proxy extraction. With authentication enabled, revealing proxy credentials or triggering a scan requires an `admin` key or WebUI session.

### Password-Protected WebUI

If `management.password` is configured:

```ts
const client = new EasyProxiesClient({
  baseUrl: 'http://127.0.0.1:9091',
  password: process.env.EASY_PROXIES_PASSWORD,
})

await client.login()
const nodes = await client.getNodes()
```

## Security Notes

- `reveal: true` returns real proxy credentials.
- Do not expose `9091` publicly without `management.password`.
- Prefer binding the management API to `127.0.0.1` or a private network.
