import { useEffect, useState } from 'react'
import MessageList from './components/MessageList'

// Baked in at build time. The deployer must pass VITE_API_URL when building.
const API_URL = import.meta.env.VITE_API_URL || ''

export default function App() {
  const [messages, setMessages] = useState([])
  const [author, setAuthor] = useState('')
  const [body, setBody] = useState('')
  const [error, setError] = useState('')

  async function load() {
    try {
      const res = await fetch(`${API_URL}/api/messages`)
      if (!res.ok) throw new Error(`API ${res.status}`)
      setMessages(await res.json())
      setError('')
    } catch (e) {
      setError(`無法連到 API（${API_URL || '未設定 VITE_API_URL'}）：${e.message}`)
    }
  }

  async function submit(e) {
    e.preventDefault()
    const res = await fetch(`${API_URL}/api/messages`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ author, body }),
    })
    if (res.ok) {
      setBody('')
      load()
    } else {
      setError(`送出失敗：${res.status}`)
    }
  }

  useEffect(() => {
    load()
  }, [])

  return (
    <main style={{ maxWidth: 560, margin: '40px auto', fontFamily: 'system-ui, sans-serif' }}>
      <h1>Guestbook</h1>
      <p style={{ color: '#888', fontSize: 13 }}>API: {API_URL || '(未設定)'}</p>
      <form onSubmit={submit} style={{ display: 'grid', gap: 8, marginBottom: 24 }}>
        <input placeholder="名字" value={author} onChange={(e) => setAuthor(e.target.value)} />
        <textarea placeholder="留言" value={body} onChange={(e) => setBody(e.target.value)} />
        <button type="submit">送出</button>
      </form>
      {error && <p style={{ color: 'crimson' }}>{error}</p>}
      <MessageList messages={messages} />
    </main>
  )
}
