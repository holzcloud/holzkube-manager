// SPDX-FileCopyrightText: 2023 shadcn
// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only AND MIT

import {
  CircleCheckIcon,
  InfoIcon,
  Loader2Icon,
  OctagonXIcon,
  TriangleAlertIcon,
} from 'lucide-react'
import { Toaster as Sonner, type ToasterProps } from 'sonner'
import { useTheme } from '@/hooks/useTheme'

const Toaster = ({ ...props }: ToasterProps) => {
  // shadcn ships this wired to next-themes. holzkube-manager has its own two-value
  // theme and does not carry a second theming layer, so the copy in
  // this repository reads ours instead. This is what copying shadcn components
  // in buys: the component is source, not a dependency with an opinion.
  const { theme } = useTheme()

  return (
    <Sonner
      theme={theme as ToasterProps['theme']}
      className="toaster group"
      icons={{
        success: <CircleCheckIcon className="size-4" />,
        info: <InfoIcon className="size-4" />,
        warning: <TriangleAlertIcon className="size-4" />,
        error: <OctagonXIcon className="size-4" />,
        loading: <Loader2Icon className="size-4 animate-spin" />,
      }}
      style={
        {
          '--normal-bg': 'var(--popover)',
          '--normal-text': 'var(--popover-foreground)',
          '--normal-border': 'var(--border)',
          '--border-radius': 'var(--radius)',
        } as React.CSSProperties
      }
      toastOptions={{
        classNames: {
          toast: 'cn-toast',
          // Sonner parks its dismiss chip centred on the panel's
          // top-LEFT corner, so two thirds of it sits outside the toast and it
          // cuts across the corner radius -- and on a bottom-right toast that
          // is the edge facing the page. Pull it inside, on the trailing edge.
          // Below md the chip becomes a 44px square in the corner and drops its
          // border: a bordered chip grown to 44px would be a box drawn on the
          // toast, so the X stays its size and the square around it is the
          // target. Its centre moves 2px (24 to 22 from the corner).
          closeButton:
            'top-3! right-3! left-auto! size-6! translate-x-0! translate-y-0! border-border bg-transparent max-md:size-11! max-md:top-0! max-md:right-0! max-md:border-transparent!',
        },
      }}
      {...props}
    />
  )
}

export { Toaster }
