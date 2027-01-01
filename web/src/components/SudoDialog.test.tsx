// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ReactNode } from 'react'
import { describe, expect, it, vi } from 'vitest'
import { api, onSudoRequired, type Problem, type SudoChallenge } from '@/api'
import { SESSION_QUERY_KEY } from '@/hooks/useSession'
import { PROBLEM_BASE_URI } from '@/test/problem-fixtures'
import { SessionExpiryWatcher, SudoDialog } from './SudoDialog'

/**
 * The dialog now asks whether this session came through the identity provider,
 * because an operator who signed in that way has no password to type -- so it
 * needs a query client the way every other component that reads the identity
 * does. Wrapped here rather than mocked away: the question it asks is part of
 * what it renders, and a fixture that answered it some other way would be
 * testing a different component.
 */
function renderDialog(node: ReactNode, identity?: { sso: boolean }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  if (identity) {
    // Seeded rather than fetched, because the dialog never fetches: it reads
    // the identity the shell already holds. Seeding the same key is what a
    // signed-in page looks like to it.
    client.setQueryData(SESSION_QUERY_KEY, {
      id: 'u1',
      username: 'holz',
      dry_run: false,
      role: 'admin',
      ...identity,
    })
  }
  return render(<QueryClientProvider client={client}>{node}</QueryClientProvider>)
}

/**
 * The most expensive behavioural claim this plan makes, proven here instead of
 * being deferred to a browser: a 428 opens the password prompt and the original
 * request is replayed unchanged afterwards, so the operator does not lose what
 * they typed.
 *
 * The client is faked at the only place it touches the outside world -- the
 * global fetch -- which is also what makes "unchanged body and headers"
 * checkable: the test compares the recorded arguments of the first call and the
 * replay call directly, rather than trusting a claim about them.
 *
 * No server runs.
 */

/**
 * The type is composed from the code's first segment, a fixture convention that
 * for some codes names a type the taxonomy does not contain. Nothing reads the
 * type -- `presentationFor` branches on `code` alone -- so the convention costs
 * nothing and is left alone here.
 */
function problemResponse(status: number, code: string, detail: string, headers = {}): Response {
  const body: Problem = {
    type: `${PROBLEM_BASE_URI}${code.split('.')[0]}`,
    title: 'Re-authentication required',
    status,
    detail,
    instance: '/requests/deadbeef',
    code,
  }
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/problem+json', ...headers },
  })
}

function noContent(): Response {
  return new Response(null, { status: 204 })
}

type FetchCall = [string, RequestInit]

/** The recorded arguments of one fetch call, or a failure if it never happened. */
function callAt(fetchMock: { mock: { calls: unknown[][] } }, index: number): FetchCall {
  const call = fetchMock.mock.calls[index]
  if (call === undefined) {
    throw new Error(`expected a fetch call at index ${index}`)
  }
  return call as FetchCall
}

function pathsCalled(fetchMock: { mock: { calls: unknown[][] } }): string[] {
  return fetchMock.mock.calls.map((call) => String(call[0]))
}

/** Records every (input, init) pair the pipeline hands to fetch. */
function recordingFetch(...responses: Array<() => Response>) {
  let call = 0
  const fetchMock = vi.fn(async () => {
    const next = responses[call]
    call += 1
    if (next === undefined) {
      throw new Error(`unexpected fetch call #${call}`)
    }
    return next()
  })
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

describe('SudoDialog', () => {
  it('opens on a 428, names the action, and replays the original request unchanged', async () => {
    const fetchMock = recordingFetch(
      () => problemResponse(428, 'sudo.required', 'This action is destructive.'),
      () => noContent(), // POST /api/v1/auth/sudo
      () => noContent(), // the replay
    )
    const user = userEvent.setup()

    renderDialog(<SudoDialog />)

    const pending = api.changePassword('old-password-1', 'new-password-1')

    const dialog = await screen.findByRole('dialog')
    expect(dialog).toHaveTextContent('Change the operator password')
    expect(dialog).toHaveTextContent('asks for your password again')

    await user.type(screen.getByLabelText('Password'), 'old-password-1')
    await user.click(screen.getByRole('button', { name: 'Confirm' }))

    await expect(pending).resolves.toBeUndefined()

    expect(fetchMock).toHaveBeenCalledTimes(3)

    const first = callAt(fetchMock, 0)
    const sudo = callAt(fetchMock, 1)
    const replay = callAt(fetchMock, 2)

    // Exactly one call to the sudo endpoint, and it is the middle one.
    expect(sudo[0]).toBe('/api/v1/auth/sudo')
    expect(pathsCalled(fetchMock).filter((path) => path === '/api/v1/auth/sudo')).toHaveLength(1)

    // The replay is the original request: same path, same body, same headers.
    expect(replay[0]).toBe(first[0])
    expect(replay[0]).toBe('/api/v1/account/password')
    expect(replay[1].body).toBe(first[1].body)
    expect(replay[1].body).toBe(
      JSON.stringify({ current_password: 'old-password-1', new_password: 'new-password-1' }),
    )
    expect(replay[1].headers).toEqual(first[1].headers)
    expect(replay[1].credentials).toBe('same-origin')

    // And the CSRF preconditions survived the replay, by value.
    const headers = replay[1].headers as Record<string, string>
    expect(headers['X-Holzkube-Manager-CSRF']).toBe('1')
    expect(headers['Content-Type']).toBe('application/json')

    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  })

  it('does not replay anything when the operator cancels', async () => {
    const fetchMock = recordingFetch(() =>
      problemResponse(428, 'sudo.required', 'This action is destructive.'),
    )
    const user = userEvent.setup()

    renderDialog(<SudoDialog />)

    // The rejection handler is attached immediately: the promise settles the
    // moment Cancel is clicked, and an unobserved rejection in between would be
    // reported as an unhandled error rather than as the assertion below.
    const pending = api.changePassword('old-password-1', 'new-password-1')
    const settled = pending.catch((error: unknown) => error)

    await screen.findByRole('dialog')
    await user.click(screen.getByRole('button', { name: 'Cancel' }))

    // The caller learns the action did not happen, and learns why: the original
    // 428 comes back so the calling form can stay exactly as it was.
    await expect(settled).resolves.toMatchObject({ code: 'sudo.required' })

    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(pathsCalled(fetchMock).filter((path) => path === '/api/v1/auth/sudo')).toHaveLength(0)
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  })

  it('stays open and explains itself when the re-authentication password is wrong', async () => {
    const fetchMock = recordingFetch(
      () => problemResponse(428, 'sudo.required', 'This action is destructive.'),
      () => problemResponse(401, 'auth.unauthenticated', 'Username or password is not correct.'),
    )
    const user = userEvent.setup()

    renderDialog(<SudoDialog />)

    const pending = api.changePassword('old-password-1', 'new-password-1')
    void pending.catch(() => undefined)

    await screen.findByRole('dialog')
    await user.type(screen.getByLabelText('Password'), 'the-wrong-one')
    await user.click(screen.getByRole('button', { name: 'Confirm' }))

    expect(await screen.findByText('Username or password is not correct.')).toBeInTheDocument()
    // Announced, not just drawn: a screen-reader user typing a password has no
    // other way to learn it was refused.
    expect(screen.getByRole('alert')).toHaveTextContent('Username or password is not correct.')
    // Still open: the pending action has not been thrown away.
    expect(screen.getByRole('dialog')).toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('shows the remaining wait, and never a lockout, when re-authentication is rate limited', async () => {
    recordingFetch(
      () => problemResponse(428, 'sudo.required', 'This action is destructive.'),
      () => problemResponse(429, 'ratelimit.delayed', 'Too many attempts.', { 'Retry-After': '8' }),
    )
    const user = userEvent.setup()

    renderDialog(<SudoDialog />)
    const pending = api.changePassword('old-password-1', 'new-password-1')
    void pending.catch(() => undefined)

    await screen.findByRole('dialog')
    await user.type(screen.getByLabelText('Password'), 'old-password-1')
    await user.click(screen.getByRole('button', { name: 'Confirm' }))

    const message = await screen.findByText(/Try again in 8 seconds/)
    expect(message).toBeInTheDocument()
    expect(message.textContent).not.toMatch(/lock|locked|disabled|suspend/i)

    // The action is still pending behind the dialog; abandon it so the test
    // does not leave a promise nobody will ever settle.
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
  })

  it('settles the first challenge when a second one displaces it', async () => {
    // Two destructive requests 428 while the dialog is open. The registration
    // handler used to reset `settled` and replace the challenge, dropping the
    // first caller's `settle` on the floor: its promise never resolved, so the
    // caller's `await` hung for the life of the page with no error and no
    // toast. The node actions make this reachable from one screen.
    const fetchMock = recordingFetch(
      () => problemResponse(428, 'sudo.required', 'This action is destructive.'),
      () => problemResponse(428, 'sudo.required', 'This action is destructive.'),
    )

    renderDialog(<SudoDialog />)

    const first = api.changePassword('old-password-1', 'new-password-1')
    const firstSettled = first.catch((error: unknown) => error)
    await screen.findByRole('dialog')

    const second = api.changePassword('old-password-2', 'new-password-2')
    const secondSettled = second.catch((error: unknown) => error)

    // The displaced challenge is a refused challenge: its caller is told the
    // action did not happen instead of waiting forever.
    await expect(firstSettled).resolves.toMatchObject({ code: 'sudo.required' })

    expect(fetchMock).toHaveBeenCalledTimes(2)
    // The second challenge is the live one and is still awaiting an answer.
    await screen.findByRole('dialog')
    void secondSettled
  })

  it('does not prompt for a 428 when nothing is mounted to answer it', async () => {
    const fetchMock = recordingFetch(() =>
      problemResponse(428, 'sudo.required', 'This action is destructive.'),
    )

    await expect(api.changePassword('old-password-1', 'new-password-1')).rejects.toMatchObject({
      code: 'sudo.required',
    })
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})

describe('SessionExpiryWatcher', () => {
  it('turns a 401 during ordinary work into a login transition with an explanation', async () => {
    recordingFetch(() =>
      problemResponse(401, 'auth.unauthenticated', 'Your session is no longer valid.'),
    )
    const onExpired = vi.fn()

    renderDialog(<SessionExpiryWatcher onExpired={onExpired} />)

    await expect(api.audit()).rejects.toMatchObject({ code: 'auth.unauthenticated' })

    await waitFor(() => expect(onExpired).toHaveBeenCalledTimes(1))
    const problem = onExpired.mock.calls[0]?.[0] as Problem
    expect(problem.code).toBe('auth.unauthenticated')
    // An explanation, not a blank screen and not a bare status code.
    expect(problem.detail).toBe('Your session is no longer valid.')
  })

  it('leaves the session probe alone: a 401 from /auth/me is an answer, not an expiry', async () => {
    recordingFetch(() => problemResponse(401, 'auth.unauthenticated', 'No session.'))
    const onExpired = vi.fn()

    renderDialog(<SessionExpiryWatcher onExpired={onExpired} />)

    await expect(api.me()).rejects.toMatchObject({ code: 'auth.unauthenticated' })
    expect(onExpired).not.toHaveBeenCalled()
  })

  it('stops listening once unmounted', async () => {
    recordingFetch(() =>
      problemResponse(401, 'auth.unauthenticated', 'Your session is no longer valid.'),
    )
    const onExpired = vi.fn()

    const view = renderDialog(<SessionExpiryWatcher onExpired={onExpired} />)
    view.unmount()

    await expect(api.audit()).rejects.toMatchObject({ code: 'auth.unauthenticated' })
    expect(onExpired).not.toHaveBeenCalled()
  })
})

/**
 * The reason the dialog gives is the action's when the action has one.
 *
 * The dialog's default sentence -- "changes something that cannot simply be
 * undone" -- is the reason the sudo window exists and is true of almost
 * everything behind it. Renewing a cluster certificate is the exception: the
 * server proves the new certificate against a node before it replaces the one
 * in use, so a failure changes nothing. Saying the default there would tell an
 * operator something false about what they are about to do, which is worse than
 * saying nothing.
 *
 * `api.test.ts` proves the label is chosen; this proves it is displayed.
 */
describe('the sudo dialog explains the action it is asking about', () => {
  it('gives a certificate renewal its own reason instead of the general one', async () => {
    recordingFetch(() => problemResponse(428, 'sudo.required', 'This action is destructive.'))
    const user = userEvent.setup()

    renderDialog(<SudoDialog />)

    const pending = api.certificate.renew('c1')
    const settled = pending.catch((error: unknown) => error)

    const dialog = await screen.findByRole('dialog')
    expect(dialog).toHaveTextContent('Renew this cluster’s certificate')
    expect(dialog).toHaveTextContent('Nothing is lost if it fails')
    expect(dialog).not.toHaveTextContent('cannot simply be undone')

    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    await expect(settled).resolves.toMatchObject({ code: 'sudo.required' })
  })

  it('falls back to the general reason for an action that has no reason of its own', async () => {
    recordingFetch(() => problemResponse(428, 'sudo.required', 'This action is destructive.'))
    const user = userEvent.setup()

    renderDialog(<SudoDialog />)

    const pending = api.changePassword('old-password-1', 'new-password-1')
    const settled = pending.catch((error: unknown) => error)

    const dialog = await screen.findByRole('dialog')
    expect(dialog).toHaveTextContent('Change the operator password')
    expect(dialog).toHaveTextContent('cannot simply be undone')

    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    await expect(settled).resolves.toMatchObject({ code: 'sudo.required' })
  })
})

/**
 * The dead end an operator walked into on real hardware.
 *
 * They signed in through Authentik, clicked a destructive action, and were
 * handed a field for a password their account does not have -- on a host
 * declared SSO-only, where the password routes are refused outright. There was
 * no way through: every destructive action in the product, gated behind a form
 * that could not be completed.
 *
 * The route for it existed the whole time. GET /api/v1/auth/oidc/sudo sends the
 * browser to the provider with prompt=login, checks on the way back that the
 * same identity came back and that the provider re-authenticated rather than
 * reusing a session, and only then opens the window. Nothing offered it.
 */
describe('SudoDialog with an identity provider', () => {
  it('offers the provider instead of a password when the session came through one', async () => {
    recordingFetch(() => problemResponse(428, 'sudo.required', 'This action is destructive.'))
    const user = userEvent.setup()

    renderDialog(<SudoDialog />, { sso: true })

    const pending = api.changePassword('old-password-1', 'new-password-1')
    const settled = pending.catch((error: unknown) => error)

    const dialog = await screen.findByRole('dialog')
    expect(dialog).toHaveTextContent('Confirm with your identity provider')
    expect(dialog).toHaveTextContent('no password here to type')

    // The field must be GONE and not merely unused: a password box beside a
    // provider button invites an operator to type something that is refused
    // before it is even read, which is the screen they were already looking at.
    expect(screen.queryByLabelText('Password')).toBeNull()
    expect(screen.getByRole('button', { name: /continue to your provider/i })).toBeTruthy()

    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    await expect(settled).resolves.toMatchObject({ code: 'sudo.required' })
  })

  it('still asks for a password when the session did not come through one', async () => {
    recordingFetch(() => problemResponse(428, 'sudo.required', 'This action is destructive.'))
    const user = userEvent.setup()

    renderDialog(<SudoDialog />, { sso: false })

    const pending = api.changePassword('old-password-1', 'new-password-1')
    const settled = pending.catch((error: unknown) => error)

    const dialog = await screen.findByRole('dialog')
    expect(dialog).toHaveTextContent('Confirm your password')
    expect(screen.getByLabelText('Password')).toBeTruthy()

    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    await expect(settled).resolves.toMatchObject({ code: 'sudo.required' })
  })
})

/**
 * What the refusal hands to the dialog, which is also what the banner after an
 * identity-provider round trip works from.
 */
describe('the challenge a refused action carries', () => {
  async function refused(call: () => Promise<unknown>): Promise<SudoChallenge> {
    recordingFetch(() => problemResponse(428, 'sudo.required', 'This action is destructive.'))
    let seen: SudoChallenge | undefined
    onSudoRequired((challenge) => {
      seen = challenge
      challenge.settle(false)
    })
    await expect(call()).rejects.toThrow()
    onSudoRequired(null)
    if (seen === undefined) throw new Error('no challenge')
    return seen
  }

  it('never offers to replay a token rotation, whose answer is the token', async () => {
    const challenge = await refused(() => api.serviceAccounts.rotate('u-9', 'ci-bot'))

    expect(challenge.replay).toBeUndefined()
    expect(challenge.action).toBe('Rotate the token (ci-bot)')
  })

  it('offers to replay a deletion, and names what would be deleted', async () => {
    const named = await refused(() => api.users.remove('u-9', 'old-admin'))
    expect(named.replay).toEqual({ method: 'DELETE', path: '/api/v1/users/u-9' })
    expect(named.action).toBe('Delete this account (old-admin)')

    const machine = await refused(() => api.machines.forget('m-1', 'node-1'))
    expect(machine.action).toBe('Forget this machine (node-1)')
  })
})
