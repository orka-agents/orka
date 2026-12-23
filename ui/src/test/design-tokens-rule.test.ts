import { RuleTester } from 'eslint'
import { afterAll, describe, it } from 'vitest'

import designTokens from '../../eslint-rules/design-tokens.js'

RuleTester.describe = describe
RuleTester.it = it
RuleTester.afterAll = afterAll

const color = { messageId: 'color' }
const font = { messageId: 'font' }

new RuleTester().run('orka/design-tokens', designTokens, {
  valid: [
    "const c = 'text-foreground bg-muted border-destructive'",
    "const c = 'border-[1.5px] text-[clamp(30px,9vw,64px)] font-[550]'",
    "const c = 'fixed inset-0 bg-black/50'",
    "const c = 'focus-visible:outline-2 text-sm text-balance'",
    "const c = 'https://example.com/#0b0b0c'",
  ],
  invalid: [
    { code: "const c = 'p-2 bg-blue-500'", errors: [color] },
    { code: "const c = 'dark:hover:text-zinc-400/80'", errors: [color] },
    { code: "const c = 'text-white'", errors: [color] },
    { code: "const c = 'bg-black'", errors: [color] },
    { code: "const c = 'stroke-[#0b0b0c]'", errors: [color] },
    { code: "const c = 'bg-[rgb(1_2_3)]'", errors: [color] },
    { code: 'const c = `border-l-red-600 ${x}`', errors: [color] },
    { code: "const c = 'font-[Inter]'", errors: [font] },
  ],
})
