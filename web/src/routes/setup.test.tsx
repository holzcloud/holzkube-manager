// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from '@tanstack/react-router'
import { render, screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/api'
import { SetupPage } from '@/routes/setup'

/**
 * The wizard asks for the one-time token only when the daemon wants one: on a
 * daemon that listens beyond loopback, the token is what keeps the first page
 * load from becoming the operator account.
 */

function statusOf(overrides: Record<string, unknown>) {
  return {
    setup_required: true,
    setup_token_required: false,
    audit_chain: { ok: true, broken_at_line: 0, file: '' },
    oidc_enabled: false,
    password_login: true,
    local_sign_in_url: '',
    talos_range: '',
    allow_prerelease: false,
    ...overrides,
  } as Awaited<ReturnType<typeof api.status>>
}

function renderSetup() {
  const rootRoute = createRootRoute({ component: Outlet })
  const setup = createRoute({
    getParentRoute: () => rootRoute,
    path: '/setup',
    component: SetupPage,
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([setup]),
    history: createMemoryHistory({ initialEntries: ['/setup'] }),
  })
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      {/* biome-ignore lint/suspicious/noExplicitAny: the test tree is not the registered one. */}
      <RouterProvider router={router as any} />
    </QueryClientProvider>,
  )
}

afterEach(() => {
  vi.restoreAllMocks()
})

describe('the setup wizard', () => {
  it('asks for the setup token when the daemon wants one', async () => {
    vi.spyOn(api, 'status').mockResolvedValue(statusOf({ setup_token_required: true }))
    renderSetup()
    expect(await screen.findByLabelText('Setup token')).toBeInTheDocument()
  })

  it('does not ask when the daemon does not', async () => {
    vi.spyOn(api, 'status').mockResolvedValue(statusOf({}))
    renderSetup()
    expect(await screen.findByLabelText('Username')).toBeInTheDocument()
    expect(screen.queryByLabelText('Setup token')).toBeNull()
  })
})
