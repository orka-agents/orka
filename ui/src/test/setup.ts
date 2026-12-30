import '@testing-library/jest-dom/vitest'
import { cleanup } from '@testing-library/react'
import { afterEach, beforeAll, afterAll } from 'vitest'
import { server } from './mocks/server'

const { jsdom } = globalThis as typeof globalThis & { jsdom: { window: Window } }
Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: jsdom.window.localStorage })

beforeAll(() => server.listen({ onUnhandledRequest: 'bypass' }))
afterEach(() => {
  cleanup()
  server.resetHandlers()
})
afterAll(() => server.close())
