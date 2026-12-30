import { describe, it, expect, vi } from 'vitest'
import { render, screen } from '@/test/test-utils'

vi.mock('zustand/middleware', () => ({
  persist: (fn: unknown) => fn,
}))

vi.mock('@tanstack/react-router', async () => {
  const actual = await vi.importActual('@tanstack/react-router')
  return { ...actual, Link: ({ children, to, ...props }: any) => <a href={to} {...props}>{children}</a>, useNavigate: () => vi.fn(), useLocation: () => ({ pathname: '/tasks' }) }
})

import { DiffViewer } from './diff-viewer'

const sampleDiff = `diff --git a/file.go b/file.go
--- a/file.go
+++ b/file.go
@@ -1,3 +1,4 @@
 package main
-import "fmt"
+import "log"
+import "os"
 func main() {}`

describe('DiffViewer', () => {
  it('renders hunk headers with blue styling', () => {
    render(<DiffViewer diff={sampleDiff} />)
    const viewer = screen.getByTestId('diff-viewer')
    const hunkHeaders = viewer.querySelectorAll('.bg-status-running-bg')
    expect(hunkHeaders.length).toBe(1)
  })

  it('renders empty diff message', () => {
    render(<DiffViewer diff="" />)
    expect(screen.getByText('No diff available')).toBeInTheDocument()
  })

  it('numbers only real source lines and keeps metadata unnumbered', () => {
    const patch = `diff --git a/note.txt b/note.txt
index 489ce0f..3e5126c 100644
--- a/note.txt
+++ b/note.txt
@@ -1 +1 @@
-old
\\ No newline at end of file
+new
\\ No newline at end of file
`
    render(<DiffViewer diff={patch} />)
    const rows = Array.from(screen.getByTestId('diff-viewer').querySelectorAll('div.flex'))

    const cells = (row: Element) => {
      const spans = row.querySelectorAll('span')
      return { old: spans[0]?.textContent ?? '', new: spans[1]?.textContent ?? '', content: spans[2]?.textContent ?? '' }
    }

    expect(rows).toHaveLength(9)
    const byContent = Object.fromEntries(rows.map((row) => [cells(row).content, cells(row)]))

    expect(byContent['-old']).toMatchObject({ old: '1', new: '' })
    expect(byContent['+new']).toMatchObject({ old: '', new: '1' })
    expect(byContent['index 489ce0f..3e5126c 100644']).toMatchObject({ old: '', new: '' })
    expect(byContent['\\ No newline at end of file']).toMatchObject({ old: '', new: '' })
  })

  it('starts later hunks at their declared positions and preserves blank context lines', () => {
    const patch = `diff --git a/a.txt b/a.txt
--- a/a.txt
+++ b/a.txt
@@ -5,3 +5,3 @@
 five
 six
-seven
+seven
@@ -12,3 +12,3 @@
 twelve
 
 thirteen
\\ No newline at end of file
`
    render(<DiffViewer diff={patch} />)
    const rows = Array.from(screen.getByTestId('diff-viewer').querySelectorAll('div.flex'))
    const cells = (row: Element) => {
      const spans = row.querySelectorAll('span')
      return { old: spans[0]?.textContent ?? '', new: spans[1]?.textContent ?? '', content: spans[2]?.textContent ?? '' }
    }
    const byContent = Object.fromEntries(rows.map((row) => [cells(row).content, cells(row)]))

    expect(byContent[' twelve']).toMatchObject({ old: '12', new: '12' })
    expect(byContent[' ']).toMatchObject({ old: '13', new: '13' })
    expect(byContent[' thirteen']).toMatchObject({ old: '14', new: '14' })
    expect(byContent['\\ No newline at end of file']).toMatchObject({ old: '', new: '' })
  })

  it('can be scrolled from the keyboard', () => {
    render(<DiffViewer diff={'@@ -1 +1 @@\n-old\n+new'} />)
    const region = screen.getByRole('region', { name: 'Diff' })
    expect(region).toHaveAttribute('tabindex', '0')
    expect(region).toContainElement(screen.getByTestId('diff-viewer'))
  })

  it('counts blank context lines whose leading space was stripped', () => {
    const patch = ['--- a/a.txt', '+++ b/a.txt', '@@ -12,4 +12,4 @@', ' twelve', '', '-old', '+new', ' fifteen', ''].join('\n')
    render(<DiffViewer diff={patch} />)
    const rows = Array.from(screen.getByTestId('diff-viewer').querySelectorAll('div.flex'))
      .map((row) => Array.from(row.querySelectorAll('span')).map((cell) => cell.textContent))

    expect(rows.slice(3)).toEqual([
      ['12', '12', ' twelve'],
      ['13', '13', ' '],
      ['14', '', '-old'],
      ['', '14', '+new'],
      ['15', '15', ' fifteen'],
    ])
  })

  it('numbers and styles source lines that resemble file headers', () => {
    const patch = `diff --git a/old.txt b/new.txt
index 7a6cea4..49e2be3 100644
--- a/old.txt
+++ b/new.txt
@@ -1,4 +1,4 @@
 heading
--- old marker
-old payload
+++ new marker
+new payload
 tail
`
    render(<DiffViewer diff={patch} />)
    const row = (content: string) => screen.getByText(content, { exact: true }).parentElement!
    const numbers = (content: string) => Array.from(row(content).querySelectorAll('span')).slice(0, 2).map((cell) => cell.textContent)

    expect(numbers('--- old marker')).toEqual(['2', ''])
    expect(row('--- old marker')).toHaveClass('bg-status-failed-bg')
    expect(numbers('+++ new marker')).toEqual(['', '2'])
    expect(row('+++ new marker')).toHaveClass('bg-status-succeeded-bg')
    expect(numbers('-old payload')).toEqual(['3', ''])
    expect(numbers('+new payload')).toEqual(['', '3'])
    expect(numbers('tail')).toEqual(['4', '4'])
    expect(numbers('--- a/old.txt')).toEqual(['', ''])
    expect(numbers('+++ b/new.txt')).toEqual(['', ''])
  })

  it('recognizes headers between complete hunks with implicit and zero line counts', () => {
    const patch = `--- a/changed.txt
+++ b/changed.txt
@@ -1 +1 @@
--- removed marker
\\ No newline at end of file
+++ added marker
\\ No newline at end of file
--- /dev/null
+++ b/added.txt
@@ -0,0 +1,2 @@
+++ first addition
+second addition
--- a/deleted.txt
+++ /dev/null
@@ -3,2 +0,0 @@
--- first deletion
-second deletion
`
    render(<DiffViewer diff={patch} />)
    const row = (content: string) => screen.getByText(content, { exact: true }).parentElement!
    const numbers = (content: string) => Array.from(row(content).querySelectorAll('span')).slice(0, 2).map((cell) => cell.textContent)

    expect(numbers('--- removed marker')).toEqual(['1', ''])
    expect(numbers('+++ added marker')).toEqual(['', '1'])
    expect(numbers('+++ first addition')).toEqual(['', '1'])
    expect(numbers('+second addition')).toEqual(['', '2'])
    expect(numbers('--- first deletion')).toEqual(['3', ''])
    expect(numbers('-second deletion')).toEqual(['4', ''])
    for (const header of ['--- /dev/null', '+++ b/added.txt', '--- a/deleted.txt', '+++ /dev/null']) {
      expect(numbers(header)).toEqual(['', ''])
      expect(row(header)).toHaveClass('font-semibold')
    }
    for (const marker of screen.getAllByText('\\ No newline at end of file', { exact: true })) {
      const spans = marker.parentElement!.querySelectorAll('span')
      expect([spans[0].textContent, spans[1].textContent]).toEqual(['', ''])
    }
  })
})
