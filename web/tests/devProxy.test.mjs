import assert from 'node:assert/strict'
import test from 'node:test'
import { loadConfigFromFile } from 'vite'

const key = 'EP_DEV_API_URL'
const configFile = new URL('../vite.config.ts', import.meta.url).pathname

async function config(target, command = 'serve') {
  const previous = process.env[key]
  if (target === undefined) delete process.env[key]
  else process.env[key] = target
  try {
    return (await loadConfigFromFile({ command, mode: 'development' }, configFile)).config
  } finally {
    if (previous === undefined) delete process.env[key]
    else process.env[key] = previous
  }
}

test('dev server does not proxy API requests by default', async () => {
  assert.equal((await config(undefined)).server.proxy?.['/api'], undefined)
})

test('dev server can explicitly proxy to a loopback test backend', async () => {
  assert.equal((await config('http://127.0.0.1:19091')).server.proxy['/api'].target,
    'http://127.0.0.1:19091')
})

test('dev proxy rejects production port, remote hosts, and unvalidated URLs', async () => {
  for (const url of ['http://127.0.0.1:9091', 'http://localhost:9091', 'http://[::1]:9091',
    'http://example.test:19091', 'http://127.0.0.1', 'http://127.0.0.1:19091/api',
    'http://user:secret@127.0.0.1:19091', 'invalid']) {
    await assert.rejects(config(url), /EP_DEV_API_URL/)
  }
})

test('production build does not use the development proxy setting', async () => {
  assert.equal((await config('http://127.0.0.1:9091', 'build')).server.proxy?.['/api'], undefined)
})
