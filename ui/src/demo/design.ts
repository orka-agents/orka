const choice: unknown = import.meta.env.MODE === 'demo' ? import.meta.env.VITE_ORKA_PREVIEW : undefined

export const design = choice === 'tide' || choice === 'operations' || choice === 'focus' ? choice : undefined
