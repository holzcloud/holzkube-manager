// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import type { ComponentProps, MouseEvent } from 'react'
import { api } from '@/api'
import { notify } from '@/components/Toaster'
import { messageFor, ProblemError, presentationFor } from '@/lib/problem'

/**
 * A link to a file that hands out cluster credentials or cluster data.
 *
 * The server wants an open sudo window for it. A navigation cannot answer that
 * refusal with a password dialog -- it would show the problem document as a
 * page -- so the click asks first, which opens the dialog if it has to, and
 * navigates only once the answer is yes. The address stays on the anchor: what
 * the link points at is still readable, and the server refuses a navigation that
 * goes around this.
 */
export function DownloadLink({
  href,
  what,
  children,
  ...props
}: Omit<ComponentProps<'a'>, 'href' | 'onClick' | 'onAuxClick'> & {
  href: string
  /** What is being downloaded, named in the password dialog. */
  what: string
}) {
  const start = async (event: MouseEvent) => {
    event.preventDefault()
    try {
      await api.confirmDownload(what)
    } catch (error) {
      // Cancelling the dialog ends here with the refusal it was opened for.
      // That is an answer, not something to report.
      if (!(error instanceof ProblemError && presentationFor(error.problem) === 'sudo-prompt')) {
        notify.error(messageFor(error))
      }
      return
    }
    const link = document.createElement('a')
    link.href = href
    link.click()
  }

  return (
    <a
      {...props}
      href={href}
      onClick={(event) => {
        void start(event)
      }}
      onAuxClick={(event) => {
        // The middle button opens the address in a new tab, around the dialog.
        if (event.button === 1) void start(event)
      }}
    >
      {children}
    </a>
  )
}
