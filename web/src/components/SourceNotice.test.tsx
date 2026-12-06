// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { render, screen } from '@testing-library/react'
import { NOTICES_URL, SOURCE_URL, SourceNotice } from '@/components/SourceNotice'

describe('SourceNotice', () => {
  it('links the source and the third-party notices the binary serves', () => {
    render(<SourceNotice />)
    expect(screen.getByRole('link', { name: 'Source' })).toHaveAttribute('href', SOURCE_URL)
    // The file internal/thirdparty writes into the bundle and the daemon serves.
    expect(screen.getByRole('link', { name: 'Licences' })).toHaveAttribute(
      'href',
      '/THIRD_PARTY_NOTICES.txt',
    )
    expect(NOTICES_URL).toBe('/THIRD_PARTY_NOTICES.txt')
  })
})
