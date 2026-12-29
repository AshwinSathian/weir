// node --test scripts/live.test.mjs: live.mjs against a server that is wrong in one way at a time.
import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import fs from 'node:fs'
import { createServer } from 'node:http'
import os from 'node:os'
import path from 'node:path'
import { test } from 'node:test'

const FILES = { 'index.html': 'home', 'docs/index.html': 'docs', '_next/static/a1.js': 'code' }
const served = { '/': 'home', '/docs/': 'docs', '/_next/static/a1.js': 'code' }

async function live(t, answer) {
  const out = fs.mkdtempSync(path.join(os.tmpdir(), 'weir-live-'))
  for (const [file, text] of Object.entries(FILES)) {
    fs.mkdirSync(path.dirname(path.join(out, file)), { recursive: true })
    fs.writeFileSync(path.join(out, file), text)
  }
  const server = createServer((req, res) => {
    const [status, body] = answer(req.url)
    res.writeHead(status).end(body)
  })
  await new Promise((r) => server.listen(0, '127.0.0.1', r))
  t.after(() => {
    server.close()
    fs.rmSync(out, { recursive: true })
  })
  const base = `http://127.0.0.1:${server.address().port}`
  const env = { ...process.env, LIVE_OUT: out, LIVE_WAIT: '1' }
  return new Promise((done) =>
    execFile(process.execPath, [path.join(import.meta.dirname, 'live.mjs'), base], { env }, (e, stdout, stderr) =>
      done({ code: e?.code ?? 0, text: stdout + stderr }),
    ),
  )
}

test('passes when every file is the one that was built, even if it takes a moment', async (t) => {
  let asked = 0
  const r = await live(t, (url) => (++asked < 4 ? [404, ''] : [200, served[url]]))
  assert.equal(r.code, 0, r.text)
  assert.match(r.text, /3 files/)
})
test('fails on an old page, an injected script, a missing file and a redirect', async (t) => {
  for (const [url, status, body] of [
    ['/', 200, 'the home of last week'],
    ['/docs/', 200, 'docs<script src="/cdn-cgi/x.js"></script>'],
    ['/_next/static/a1.js', 404, ''],
    ['/docs/', 302, ''],
  ]) {
    const r = await live(t, (u) => (u === url ? [status, body] : [200, served[u]]))
    assert.equal(r.code, 1)
    assert.match(r.text, /1 of 3 files are wrong/)
  }
})
