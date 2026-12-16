// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { type AlertingView, alertingSchema, api, onSudoRequired, type SudoChallenge } from '@/api'
import { AlertingCard } from '@/components/Alerting'

/**
 * The card for the webhook.
 *
 * The claims worth pinning are the ones a card for a secret gets wrong: the
 * address goes in and is nowhere in the browser afterwards, a switch sends the
 * switch and nothing else, and what is printed about a test message is a
 * sentence of this product's, never a text of the other end.
 */

const TOKEN = 'SECRETTOKEN-3f9c0a6e51b24f08'
const ADDRESS = `https://ntfy.example.com/holzkube?auth=${TOKEN}`

const KINDS: [string, string][] = [
  ['node-unreachable', 'Node not reachable'],
  ['node-temperature', 'Node temperature'],
  ['node-disk', 'Node disk'],
  ['host', 'This host'],
  ['backup-overdue', 'Etcd snapshots overdue'],
  ['client-certificate', 'Client certificate'],
  ['cluster-certificate', 'Certificates in the cluster'],
  ['config-drift', 'Configuration drift'],
]

const target = {
  display: 'https://ntfy.example.com',
  scheme: 'https',
  host: 'ntfy.example.com',
  port: '',
  plain: false,
  loopback: false,
}

function view(overrides: Partial<AlertingView> = {}): AlertingView {
  return {
    state: 'on',
    configured: true,
    enabled: true,
    dry_run: false,
    target,
    kinds: KINDS.map(([kind, label]) => ({ kind, label, enabled: true })),
    delivering: null,
    last_delivery: null,
    last_test: null,
    open: [],
    events: [],
    ...overrides,
  }
}

const notSetUp = () =>
  view({ state: 'not-set-up', configured: false, enabled: false, target: null })

function renderCard(data: AlertingView = view()) {
  vi.spyOn(api.alerting, 'get').mockResolvedValue(data)
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  const rendered = render(
    <QueryClientProvider client={client}>
      <AlertingCard />
    </QueryClientProvider>,
  )
  return { client, ...rendered }
}

const field = () => screen.findByLabelText('Webhook address') as Promise<HTMLInputElement>
const button = (name: string) => screen.getByRole('button', { name })

/** Everything the browser still holds that a later look could read. */
function everythingKept(client: QueryClient): string {
  return JSON.stringify({
    page: document.body.innerHTML,
    queries: client
      .getQueryCache()
      .getAll()
      .map((q) => q.state),
    mutations: client
      .getMutationCache()
      .getAll()
      .map((m) => m.state),
  })
}

afterEach(() => {
  onSudoRequired(null)
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('the alerts card and the address', () => {
  it('never put the address back into the field, the page or a cache', async () => {
    const user = userEvent.setup()
    // A server that sent the address back by mistake: the card must not take it.
    const leaking = { ...view(), url: ADDRESS } as AlertingView
    const configure = vi.spyOn(api.alerting, 'configure').mockResolvedValue(view())
    const { client } = renderCard(leaking)

    const input = await field()
    expect(input.value).toBe('')
    expect(input).toHaveAttribute('type', 'password')
    // "off" is not honoured for a password field; this keeps a browser from
    // filling the sign-in password in.
    expect(input).toHaveAttribute('autocomplete', 'new-password')
    expect(input).toHaveAttribute('placeholder', 'https://ntfy.example.com/holzkube')
    expect(document.body.innerHTML).not.toContain(TOKEN)

    // The leaked field is only in what the mock handed the query; drop it so
    // that what is searched below is what the save itself left behind.
    vi.mocked(api.alerting.get).mockResolvedValue(view())
    client.setQueryData(['alerting'], view())

    await user.type(input, ADDRESS)
    await user.click(button('Save address'))

    await waitFor(() => expect(configure).toHaveBeenCalledTimes(1))
    await waitFor(() => expect(input.value).toBe(''))
    await waitFor(() => expect(everythingKept(client)).not.toContain(TOKEN))
    expect(screen.getByText('https://ntfy.example.com')).toBeInTheDocument()
  })

  it('does not outlive the card when the save was refused', async () => {
    const user = userEvent.setup()
    vi.spyOn(api.alerting, 'configure').mockRejectedValue(new Error('Confirm your password'))
    const { client, unmount } = renderCard()

    await user.type(await field(), ADDRESS)
    await user.click(button('Save address'))
    await screen.findByRole('alert')

    unmount()
    await waitFor(() => expect(everythingKept(client)).not.toContain(TOKEN))
  })

  it('keeps the typed address when the sudo dialog is cancelled', async () => {
    const user = userEvent.setup()
    vi.spyOn(api.alerting, 'configure').mockRejectedValue(new Error('Confirm your password'))
    renderCard()

    const input = await field()
    await user.type(input, ADDRESS)
    await user.click(button('Save address'))

    expect(await screen.findByRole('alert')).toHaveTextContent('Confirm your password')
    expect(input.value).toBe(ADDRESS)
  })

  it('drops a field the server should never send', () => {
    const parsed = alertingSchema.parse({ ...view(), url: ADDRESS })
    expect(JSON.stringify(parsed)).not.toContain(TOKEN)
  })
})

describe('what the alerts card sends', () => {
  it('sends only what was changed', async () => {
    const user = userEvent.setup()
    const data = view({
      kinds: KINDS.map(([kind, label]) => ({ kind, label, enabled: kind !== 'host' })),
    })
    const configure = vi.spyOn(api.alerting, 'configure').mockResolvedValue(data)
    renderCard(data)

    const input = await field()
    expect(button('Save address')).toBeDisabled()

    await user.type(input, 'https://ntfy.example.com/holzkube')
    await user.click(button('Save address'))
    await waitFor(() =>
      expect(configure.mock.calls).toEqual([[{ url: 'https://ntfy.example.com/holzkube' }]]),
    )
    await waitFor(() => expect(button('Remove address')).toBeEnabled())

    configure.mockClear()
    await user.click(button('Remove address'))
    await waitFor(() => expect(configure.mock.calls).toEqual([[{ url: '' }]]))

    configure.mockClear()
    const send = screen.getByRole('checkbox', { name: 'Send alerts' })
    await waitFor(() => expect(send).toBeEnabled())
    await user.click(send)
    await waitFor(() => expect(configure.mock.calls).toEqual([[{ enabled: false }]]))

    configure.mockClear()
    const disk = screen.getByRole('checkbox', { name: 'Node disk' })
    await waitFor(() => expect(disk).toBeEnabled())
    await user.click(disk)
    await waitFor(() =>
      expect(configure.mock.calls).toEqual([[{ disabled_kinds: ['node-disk', 'host'] }]]),
    )
  })

  it('does not let a read that was already under way undo a switch', async () => {
    const user = userEvent.setup()
    const without = view({
      kinds: view().kinds.map((k) => (k.kind === 'host' ? { ...k, enabled: false } : k)),
    })
    const { client } = renderCard()
    const host = await screen.findByRole('checkbox', { name: 'This host' })

    // The card reads every few seconds. This read has the setting as it was and
    // answers only after the save did, which waits for a password, say.
    let answerLate: (old: AlertingView) => void = () => {}
    vi.mocked(api.alerting.get).mockReturnValue(
      new Promise<AlertingView>((resolve) => {
        answerLate = resolve
      }),
    )
    let saved: (next: AlertingView) => void = () => {}
    const configure = vi.spyOn(api.alerting, 'configure').mockReturnValue(
      new Promise<AlertingView>((resolve) => {
        saved = resolve
      }),
    )

    await user.click(host)
    await waitFor(() => expect(configure).toHaveBeenCalledTimes(1))
    void client.refetchQueries({ queryKey: ['alerting'] })
    await waitFor(() => expect(client.isFetching({ queryKey: ['alerting'] })).toBe(1))

    saved(without)
    await waitFor(() => expect(host).not.toBeChecked())
    // Give the late answer every chance to arrive before looking.
    await act(async () => {
      answerLate(view())
      await new Promise((resolve) => setTimeout(resolve, 20))
    })
    expect(host).not.toBeChecked()
    expect(client.getQueryData(['alerting'])).toEqual(without)
  })

  it('has a switch for each of the eight kinds, and none to send without an address', async () => {
    renderCard(notSetUp())
    await field()

    for (const [, label] of KINDS) {
      expect(screen.getByRole('checkbox', { name: label })).toBeChecked()
    }
    expect(screen.getByRole('checkbox', { name: 'Send alerts' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: 'Remove address' })).not.toBeInTheDocument()
  })

  it('names the change in the sudo prompt, and posts the test with an empty document', async () => {
    const calls: [string, string | undefined, unknown][] = []
    vi.stubGlobal(
      'fetch',
      vi.fn((path: string, init: RequestInit) => {
        calls.push([path, init.method, init.body])
        return Promise.resolve(
          new Response(
            JSON.stringify({
              type: 'https://holzkube.example/problems/sudo.required',
              title: 'Confirm your password',
              status: 428,
              code: 'sudo.required',
              detail: 'This action needs a fresh password confirmation.',
            }),
            { status: 428, headers: { 'Content-Type': 'application/problem+json' } },
          ),
        )
      }),
    )
    const raised: SudoChallenge[] = []
    onSudoRequired((challenge) => {
      raised.push(challenge)
      challenge.settle(false)
    })

    await expect(api.alerting.configure({ enabled: false })).rejects.toMatchObject({
      code: 'sudo.required',
    })
    await expect(api.alerting.test()).rejects.toMatchObject({ code: 'sudo.required' })

    expect(raised[0]?.action).toBe('Change where alerts are sent')
    expect(raised[0]?.because).toMatch(/names of your clusters and nodes/)
    expect(raised[0]?.because).toMatch(/password again/)
    // A body is never offered for replay: it may carry the token.
    expect(raised[0]?.replay).toBeUndefined()
    expect(raised[1]?.action).not.toBe('Change where alerts are sent')
    expect(calls).toEqual([
      ['/api/v1/alerting', 'PUT', '{"enabled":false}'],
      ['/api/v1/alerting/test', 'POST', '{}'],
    ])
  })
})

describe('what the alerts card says', () => {
  it('says what to know before saving', async () => {
    renderCard(notSetUp())
    await field()

    expect(screen.getByText(/address is a secret/i)).toBeInTheDocument()
    expect(screen.getByText(/never shown again/i)).toBeInTheDocument()
    expect(screen.getByText(/one confirmation message/i)).toBeInTheDocument()
    expect(screen.getByText(/nothing is sent while this machine is off/i)).toBeInTheDocument()
    expect(screen.getByText(/mountpoint/i)).toBeInTheDocument()
  })

  it('warns about http to another machine', async () => {
    const plain = {
      ...target,
      display: 'http://192.168.1.10',
      scheme: 'http',
      host: '192.168.1.10',
      plain: true,
    }
    const warning = /travels unencrypted/i

    const stored = renderCard(view({ target: plain }))
    await field()
    expect(screen.getByText(warning)).toBeInTheDocument()
    stored.unmount()

    const local = renderCard(view({ target: { ...plain, loopback: true } }))
    await field()
    expect(screen.queryByText(warning)).not.toBeInTheDocument()
    local.unmount()

    const user = userEvent.setup()
    renderCard(notSetUp())
    const input = await field()
    for (const [typed, warns] of [
      ['http://192.168.1.10/hook', true],
      ['https://ntfy.example.com/holzkube', false],
      ['http://localhost/x', false],
      ['http://127.0.0.1:8080/x', false],
      ['http://[::1]/x', false],
      ['HTTP://homeserver/hook', true],
    ] as const) {
      await user.clear(input)
      await user.click(input)
      await user.paste(typed)
      expect(screen.queryByText(warning) !== null, typed).toBe(warns)
    }
  })

  it.each([
    ['not-set-up', notSetUp(), 'Not set up', /nothing is sent until an address/i, false],
    ['on', view(), 'On', /changes are sent to/i, true],
    [
      'paused',
      view({ state: 'paused', enabled: false }),
      'Paused',
      /nothing is sent while alerts are off/i,
      true,
    ],
    [
      'dry-run',
      view({ state: 'dry-run', dry_run: true }),
      'Dry-run',
      /evaluated and listed here, and nothing is sent/i,
      false,
    ],
  ])('states %s in words', async (_state, data, word, sentence, testable) => {
    renderCard(data)
    await field()

    expect(screen.getByText(word)).toBeInTheDocument()
    expect(screen.getByText(sentence)).toBeInTheDocument()
    const send = button('Send test message')
    if (testable) expect(send).toBeEnabled()
    else expect(send).toBeDisabled()
  })

  it('says why there is no test message in a dry run, and promises no confirmation', async () => {
    renderCard(view({ state: 'dry-run', dry_run: true }))
    await field()

    expect(screen.getByText(/no test message in a dry run/i)).toBeInTheDocument()
    expect(screen.getByText(/saving an address sends no confirmation/i)).toBeInTheDocument()
    expect(screen.queryByText(/one confirmation message/i)).not.toBeInTheDocument()
  })
})

describe('the result of a test message', () => {
  it.each([
    ['ok', 204, /delivered \(status 204\)/i],
    ['timeout', 0, /did not answer within 10 seconds/i],
    ['unreachable', 0, /could not be reached/i],
    ['tls', 0, /certificate is not trusted/i],
    ['refused-by-endpoint', 401, /refused the message \(status 401\).*check the address/i],
    ['rate-limited', 429, /asks to be left alone for a while/i],
    ['server-error', 500, /reports an error of its own \(status 500\)/i],
    ['redirect', 302, /redirects.*enter the final address/i],
    ['bad-address', 0, /cannot be used/i],
  ])('is a sentence for %s', async (kind, status, sentence) => {
    const user = userEvent.setup()
    vi.spyOn(api.alerting, 'test').mockResolvedValue({
      at: '2026-12-08T09:00:00Z',
      ok: kind === 'ok',
      class: kind,
      status,
      // Nothing of the other end belongs on the page, whatever arrives.
      body: 'TEXT-OF-THE-OTHER-END',
    } as Awaited<ReturnType<typeof api.alerting.test>>)
    renderCard()
    await field()

    await user.click(button('Send test message'))

    expect(await screen.findByText(sentence)).toBeInTheDocument()
    expect(document.body.innerHTML).not.toContain('TEXT-OF-THE-OTHER-END')
  })
})

describe('what happened, on the alerts card', () => {
  it('shows the last delivery, what is open and the recent events', async () => {
    renderCard(
      view({
        delivering: {
          at: '2026-12-08T09:00:00Z',
          attempts: 2,
          next_attempt_at: '2026-12-08T09:06:00Z',
          class: 'timeout',
        },
        last_delivery: {
          at: '2026-12-08T08:00:00Z',
          ok: false,
          class: 'refused-by-endpoint',
          status: 403,
          attempts: 1,
          next_attempt_at: '2026-12-08T09:30:00Z',
        },
        open: [
          {
            kind: 'node-disk',
            severity: 'warning',
            sentence: 'cp-1 (homelab): /var is 81% full.',
            announced: false,
          },
          {
            kind: 'node-unreachable',
            severity: 'critical',
            sentence: 'worker-1 (homelab) is not reachable.',
            since: '2026-12-08T07:00:00Z',
            announced: true,
          },
        ],
        events: [
          {
            id: 'e_2',
            at: '2026-12-08T07:05:00Z',
            kind: 'node-unreachable',
            transition: 'attention',
            severity: 'critical',
            sentence: 'worker-1 (homelab) stopped answering.',
            delivery: 'delivered',
          },
          {
            id: 'e_1',
            at: '2026-12-08T06:00:00Z',
            kind: '',
            transition: 'baseline',
            severity: '',
            sentence: 'No condition was open when alerts were set up.',
            delivery: 'not-sent',
          },
        ],
      }),
    )
    await field()

    const delivering = screen.getByRole('region', { name: 'Delivering now' })
    expect(delivering).toHaveTextContent('2 attempts so far')
    expect(delivering).toMatchTextContent(/next attempt/i)

    const last = screen.getByRole('region', { name: 'Last delivery' })
    expect(last).toMatchTextContent(/refused the message \(status 403\)/i)
    expect(last).toHaveTextContent('1 attempt')
    expect(last).toMatchTextContent(/tried again/i)

    const open = within(screen.getByRole('region', { name: 'Open now' })).getAllByRole('listitem')
    expect(open).toHaveLength(2)
    expect(open[0]).toHaveTextContent('critical')
    expect(open[0]).toHaveTextContent('worker-1 (homelab) is not reachable.')
    expect(open[0]).toHaveTextContent('already reported')
    expect(open[1]).toHaveTextContent('cp-1 (homelab): /var is 81% full.')
    expect(open[1]).toHaveTextContent('not reported yet')

    const events = screen.getByRole('region', { name: 'Recent events' })
    expect(events).toHaveTextContent('worker-1 (homelab) stopped answering.')
    expect(events).toHaveTextContent('No condition was open when alerts were set up.')
    expect(events).toHaveTextContent('Node not reachable')
    expect(events).toHaveTextContent('needs attention')
    expect(events).toHaveTextContent('delivered')
    expect(events).toHaveTextContent('not sent')
  })

  it('shows nothing on its way when nothing is, and says when nothing is open', async () => {
    renderCard()
    await field()

    expect(screen.queryByRole('region', { name: 'Delivering now' })).not.toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'Last delivery' })).toHaveTextContent(
      'Nothing has been sent yet.',
    )
    expect(screen.getByText('Nothing is open right now.')).toBeInTheDocument()
  })

  it('reads a list that arrives as null as an empty one', () => {
    const parsed = alertingSchema.parse({ ...view(), kinds: null, open: null, events: null })
    expect([parsed.kinds, parsed.open, parsed.events]).toEqual([[], [], []])
  })
})
