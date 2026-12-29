// After an upload: the site at a URL serves the files in out/, byte for byte.
//   node scripts/live.mjs <base URL>
// It checks every page and every script and style, so it fails on an old
// deployment, on a half-finished one and on anything Cloudflare injects into a
// page. An upload takes a few seconds to reach every place, so what is wrong
// is asked for again. `make site-deploy` runs it on a preview, before the same
// files go to production, and then on production.
import fs from 'node:fs'
import path from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'

const OUT = process.env.LIVE_OUT ?? path.resolve(import.meta.dirname, '../out')
const TRIES = 10
const WAIT = Number(process.env.LIVE_WAIT ?? 6000)

const base = process.argv[2]?.replace(/\/$/, '')
if (!/^https?:\/\/[^/]+$/.test(base ?? '')) {
  console.error('usage: node scripts/live.mjs <base URL>')
  process.exit(2)
}

let left = fs
  .readdirSync(OUT, { recursive: true })
  .map((f) => f.split(path.sep).join('/'))
  .filter((f) => /(^|\/)index\.html$|^_next\/static\/.*\.(js|css)$/.test(f))
if (!left.includes('index.html')) throw new Error(`live: no index.html in ${OUT}, build first`)
const total = left.length

/** What is wrong with one file as served, or undefined. */
async function fault(file) {
  const res = await fetch(`${base}/${file.replace(/(^|\/)index\.html$/, '$1')}`, {
    redirect: 'manual',
    signal: AbortSignal.timeout(20_000),
  })
  const body = Buffer.from(await res.arrayBuffer())
  if (res.status !== 200) return `status ${res.status}`
  if (!body.equals(fs.readFileSync(path.join(OUT, file)))) return 'not the file that was built'
}

for (let n = 1; ; n++) {
  const wrong = new Map()
  const queue = [...left]
  await Promise.all(
    Array.from({ length: 8 }, async () => {
      for (let file; (file = queue.pop()); ) {
        const why = await fault(file).catch((e) => e.cause?.code ?? e.message)
        if (why) wrong.set(file, why)
      }
    }),
  )
  left = [...wrong.keys()]
  if (left.length === 0) break
  if (n === TRIES) {
    for (const [file, why] of wrong) console.error(`live: ${file}: ${why}`)
    console.error(`live: ${left.length} of ${total} files are wrong on ${base}`)
    process.exit(1)
  }
  await sleep(WAIT)
}
console.log(`live: ${total} files on ${base} are the ones that were built`)
