import * as React from "react"
import { cva, type VariantProps } from "class-variance-authority"
import { Slot } from "radix-ui"

import { cn } from "@/lib/utils"

const badgeVariants = cva(
  "label-mono inline-flex items-center justify-center gap-1.5 bg-transparent font-medium w-fit whitespace-nowrap shrink-0 before:size-1.5 before:shrink-0 before:rounded-full before:bg-current before:content-[''] [&>svg]:size-3 [&>svg]:pointer-events-none focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring aria-invalid:text-destructive transition-colors overflow-hidden",
  {
    variants: {
      variant: {
        default: "text-foreground [a&]:hover:text-foreground/80",
        secondary:
          "text-muted-foreground [a&]:hover:text-foreground",
        destructive:
          "text-destructive [a&]:hover:text-destructive/80",
        outline:
          "text-foreground [a&]:hover:text-foreground/80",
        ghost: "text-muted-foreground [a&]:hover:text-foreground",
        link: "text-primary underline-offset-4 before:hidden [a&]:hover:underline",
      },
    },
    defaultVariants: {
      variant: "default",
    },
  }
)

function Badge({
  className,
  variant = "default",
  asChild = false,
  ...props
}: React.ComponentProps<"span"> &
  VariantProps<typeof badgeVariants> & { asChild?: boolean }) {
  const Comp = asChild ? Slot.Root : "span"

  return (
    <Comp
      data-slot="badge"
      data-variant={variant}
      className={cn(badgeVariants({ variant }), className)}
      {...props}
    />
  )
}

export { Badge }
