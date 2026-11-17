// Guestbook API: Express + Postgres.
// Reads DATABASE_URL and PORT from the environment; creates its table on start.
import express from 'express'
import pg from 'pg'
import crypto from 'node:crypto'

const PORT = Number(process.env.PORT || 8080)
const DATABASE_URL = process.env.DATABASE_URL
const CORS_ORIGIN = process.env.CORS_ORIGIN || '*'
const { SESSION_SECRET } = process.env

if (!SESSION_SECRET) {
  console.error('SESSION_SECRET is not set')
  process.exit(1)
}

// Signs message ids so clients can tell a message came from this server.
const sign = (id) => crypto.createHmac('sha256', SESSION_SECRET).update(String(id)).digest('hex').slice(0, 16)

if (!DATABASE_URL) {
  console.error('DATABASE_URL is not set')
  process.exit(1)
}

const pool = new pg.Pool({ connectionString: DATABASE_URL })

async function waitForDatabase(retries = 30) {
  for (let i = 1; i <= retries; i++) {
    try {
      await pool.query('SELECT 1')
      return
    } catch (err) {
      console.log(`waiting for database (${i}/${retries}): ${err.message}`)
      await new Promise((r) => setTimeout(r, 1000))
    }
  }
  throw new Error('database not reachable')
}

async function migrate() {
  await pool.query(`
    CREATE TABLE IF NOT EXISTS messages (
      id SERIAL PRIMARY KEY,
      author TEXT NOT NULL,
      body TEXT NOT NULL,
      created_at TIMESTAMPTZ NOT NULL DEFAULT now()
    )
  `)
}

const app = express()
app.use(express.json())
app.use((req, res, next) => {
  res.set('Access-Control-Allow-Origin', CORS_ORIGIN)
  res.set('Access-Control-Allow-Headers', 'Content-Type')
  res.set('Access-Control-Allow-Methods', 'GET,POST,OPTIONS')
  if (req.method === 'OPTIONS') return res.sendStatus(204)
  next()
})

app.get('/healthz', async (_req, res) => {
  try {
    await pool.query('SELECT 1')
    res.json({ ok: true })
  } catch (err) {
    res.status(503).json({ ok: false, error: err.message })
  }
})

app.get('/api/messages', async (_req, res) => {
  const { rows } = await pool.query(
    'SELECT id, author, body, created_at FROM messages ORDER BY id DESC LIMIT 50'
  )
  res.json(rows.map((m) => ({ ...m, sig: sign(m.id) })))
})

app.post('/api/messages', async (req, res) => {
  const author = String(req.body?.author || '').trim().slice(0, 50)
  const body = String(req.body?.body || '').trim().slice(0, 500)
  if (!author || !body) return res.status(400).json({ error: 'author and body are required' })
  const { rows } = await pool.query(
    'INSERT INTO messages (author, body) VALUES ($1, $2) RETURNING id, author, body, created_at',
    [author, body]
  )
  res.status(201).json({ ...rows[0], sig: sign(rows[0].id) })
})

await waitForDatabase()
await migrate()
app.listen(PORT, '0.0.0.0', () => console.log(`guestbook api listening on :${PORT}`))
