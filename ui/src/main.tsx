import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import '@fontsource-variable/geist'
import '@fontsource-variable/geist-mono'
import './index.css'
import { App } from './app'

async function start() {
  if (import.meta.env.MODE === 'demo') {
    const { installDemo } = await import('./demo')
    installDemo()
  }
  const root = document.getElementById('root')
  if (!root) throw new Error('missing #root element')
  createRoot(root).render(
    <StrictMode>
      <App />
    </StrictMode>,
  )
}

void start()
