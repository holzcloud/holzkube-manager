// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/api'
import { MetricsCard, PasswordCard, SettingsPage } from '@/routes/settings'

/**
 * The password form, which is why this screen exists.
 *
 * `POST /api/v1/account/password` and the 428 sudo flow were in place from the
 * first release with no way to reach either from the interface, so what was
 * missing was an entry point — and the thing that has to be true of
 * it is that the sudo dialog does not cost the operator what they typed.
 */

function wrap(node: ReactNode) {
  const client = new QueryClient({ defaultOptions: { mutations: { retry: false } } })
  return render(<QueryClientProvider client={client}>{node}</QueryClientProvider>)
}

describe('the password form', () => {
  it('refuses two new passwords that do not match, without asking the server', () => {
    wrap(<PasswordCard />)

    fireEvent.change(screen.getByLabelText('Current password'), { target: { value: 'old' } })
    fireEvent.change(screen.getByLabelText('New password'), { target: { value: 'first' } })
    fireEvent.change(screen.getByLabelText('New password again'), { target: { value: 'second' } })
    fireEvent.click(screen.getByRole('button', { name: 'Change password' }))

    // The server takes one new password and cannot see the confirmation at
    // all, so this mismatch has to be caught here — otherwise somebody changes
    // their password to something they cannot reproduce.
    expect(screen.getByText('The two new passwords do not match.')).toBeInTheDocument()
  })

  it('will not submit without a current password', () => {
    wrap(<PasswordCard />)

    fireEvent.change(screen.getByLabelText('New password'), { target: { value: 'new' } })
    expect(screen.getByRole('button', { name: 'Change password' })).toBeDisabled()
  })

  it('says that cancelling the sudo dialog does not lose what was typed', () => {
    wrap(<PasswordCard />)
    expect(screen.getByText(/exactly as it is/)).toBeInTheDocument()
  })

  it('keeps what was typed across a re-render, which is what the dialog does to it', () => {
    const { rerender } = wrap(<PasswordCard />)

    fireEvent.change(screen.getByLabelText('New password'), { target: { value: 'kept' } })

    // The sudo dialog renders above this form rather than replacing it, so the
    // form re-renders and does not unmount. That is the mechanism the claim
    // above rests on, and this is it exercised rather than asserted in prose.
    const client = new QueryClient()
    rerender(
      <QueryClientProvider client={client}>
        <PasswordCard />
      </QueryClientProvider>,
    )

    expect(screen.getByLabelText('New password')).toHaveValue('kept')
  })
})

/**
 * The metrics card.
 *
 * `/metrics` needs no session, because a scraper cannot log in — which makes
 * it reachable and completely undiscoverable. An operator who does not already
 * know the convention has no way to learn this instance exports anything. This
 * card is the only place that says so, which is why what it says is asserted
 * rather than assumed.
 */
describe('the metrics card', () => {
  it('names the path a scraper has to be pointed at', () => {
    wrap(<MetricsCard />)
    expect(screen.getByText('/metrics')).toBeInTheDocument()
  })

  it('says the endpoint needs no session, and what guards it instead', () => {
    wrap(<MetricsCard />)

    // Left unsaid, "no session" reads as "unprotected", and an operator who
    // believes that either panics or moves the listener somewhere worse.
    expect(screen.getByText(/needs no session/i)).toBeInTheDocument()
    expect(screen.getByText(/host allowlist/i)).toBeInTheDocument()
  })

  it('says the endpoint sends nothing, and where the alerts are set up', () => {
    wrap(<MetricsCard />)

    // Two different things that are easy to take for one: a scraper reads this
    // endpoint, and the messages this product sends are set up elsewhere.
    expect(screen.getByText(/sends nothing by itself/i)).toBeInTheDocument()
    expect(screen.getByText(/keeps no history/i)).toBeInTheDocument()
    expect(screen.getByText(/Alerts card/)).toBeInTheDocument()
  })

  it('says an expired certificate is a negative number rather than a missing one', () => {
    wrap(<MetricsCard />)

    // The one metric whose sign carries meaning. An alert rule written against
    // it has to know that "no data" is not how expiry shows up.
    expect(screen.getByText(/negative once it has expired/i)).toBeInTheDocument()
  })
})

/**
 * Where the alerts are set up. Every route behind the card is an
 * administrator's, so anybody else would get a card of refusals.
 */
describe('the alerts card on the settings page', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  function signedInAs(role: 'admin' | 'reader') {
    // Nothing else on the page is under test, and nothing may leave the test.
    vi.stubGlobal(
      'fetch',
      vi.fn(() => new Promise<Response>(() => {})),
    )
    const me = vi
      .spyOn(api, 'me')
      .mockResolvedValue({ id: 'u-1', username: 'operator', dry_run: false, role, sso: false })
    const alerting = vi.spyOn(api.alerting, 'get').mockReturnValue(new Promise(() => {}))
    wrap(<SettingsPage />)
    return { me, alerting }
  }

  it('is there for an admin', async () => {
    signedInAs('admin')
    expect(await screen.findByText('Alerts')).toBeInTheDocument()
  })

  it('is not there for a reader, and nothing is asked on their behalf', async () => {
    const { me, alerting } = signedInAs('reader')
    await vi.waitFor(() => expect(me).toHaveBeenCalled())
    await new Promise((resolve) => setTimeout(resolve, 50))

    expect(screen.queryByText('Alerts')).not.toBeInTheDocument()
    expect(alerting).not.toHaveBeenCalled()
  })
})
