// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api, type WallLink } from '@/api'
import { WallLinks } from '@/components/WallLinks'

/** A wall link is for one cluster, and the card has to say which. */

const clusters = [
  { id: 'c-1', name: 'home' },
  { id: 'c-2', name: 'lab' },
]

const link = (overrides: Partial<WallLink>): WallLink => ({
  id: 'l-1',
  label: 'Office',
  cluster_id: 'c-1',
  created_at: '',
  created_by: '',
  last_used_at: '',
  ...overrides,
})

function show() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  render(
    <QueryClientProvider client={client}>
      <WallLinks clusters={clusters} />
    </QueryClientProvider>,
  )
}

afterEach(() => {
  vi.restoreAllMocks()
})

describe('WallLinks', () => {
  it('makes the link for the cluster that was chosen', async () => {
    const user = userEvent.setup()
    vi.spyOn(api.wallLinks, 'list').mockResolvedValue({ links: [] })
    const create = vi.spyOn(api.wallLinks, 'create').mockResolvedValue({
      link: link({ cluster_id: 'c-2' }),
      token: 'hkw_example',
      notice: 'Shown once.',
    })
    show()

    await user.type(screen.getByLabelText('Which screen is this for?'), 'Office')
    await user.selectOptions(screen.getByLabelText('Cluster'), 'c-2')
    await user.click(screen.getByRole('button', { name: 'Make a link' }))

    expect(create).toHaveBeenCalledWith('Office', 'c-2')
    expect(await screen.findByText(/\/wall\?cluster=c-2#k=hkw_example/)).toBeInTheDocument()
  })

  it('says that a link from before opens nothing', async () => {
    vi.spyOn(api.wallLinks, 'list').mockResolvedValue({ links: [link({ cluster_id: '' })] })
    show()

    expect((await screen.findAllByText(/opens nothing/)).length).toBeGreaterThan(0)
  })
})
