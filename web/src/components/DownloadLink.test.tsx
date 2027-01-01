// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { DownloadLink } from '@/components/DownloadLink'
import { SudoDialog } from '@/components/SudoDialog'
import { PROBLEM_BASE_URI } from '@/test/problem-fixtures'

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

const href = '/api/v1/clusters/c-1/kubeconfig'

function refusal(): Response {
  return new Response(
    JSON.stringify({
      type: `${PROBLEM_BASE_URI}sudo-required`,
      title: 'Re-authentication required',
      status: 428,
      code: 'sudo.required',
    }),
    { status: 428, headers: { 'Content-Type': 'application/problem+json' } },
  )
}

function setup() {
  const followed: string[] = []
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    followed.push(this.getAttribute('href') ?? '')
  })
  const answers = [
    refusal(),
    new Response(null, { status: 204 }),
    new Response(null, { status: 204 }),
  ]
  const asked: string[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      asked.push(path)
      return answers.shift() ?? new Response(null, { status: 500 })
    }),
  )
  render(
    <QueryClientProvider client={new QueryClient()}>
      <SudoDialog />
      <DownloadLink href={href} what="kubeconfig of homelab">
        Download a kubeconfig
      </DownloadLink>
    </QueryClientProvider>,
  )
  return { followed, asked, user: userEvent.setup() }
}

describe('DownloadLink', () => {
  it('asks for the password before it follows the link', async () => {
    const { followed, asked, user } = setup()

    await user.click(screen.getByRole('link', { name: 'Download a kubeconfig' }))

    const dialog = await screen.findByRole('dialog')
    expect(dialog).toHaveTextContent('Download (kubeconfig of homelab)')
    expect(followed).toEqual([])

    await user.type(screen.getByLabelText('Password'), 'a-password-1')
    await user.click(screen.getByRole('button', { name: 'Confirm' }))

    await waitFor(() => expect(followed).toEqual([href]))
    // The file itself is never fetched by the page: the browser does that.
    expect(asked).toEqual(['/api/v1/auth/sudo', '/api/v1/auth/sudo', '/api/v1/auth/sudo'])
  })

  it('follows nothing when the dialog is cancelled', async () => {
    const { followed, user } = setup()

    await user.click(screen.getByRole('link', { name: 'Download a kubeconfig' }))
    await user.click(await screen.findByRole('button', { name: 'Cancel' }))

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(followed).toEqual([])
  })
})
