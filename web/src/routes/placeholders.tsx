// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

import { createRoute } from '@tanstack/react-router'
import { ComingSoon } from '@/components/ComingSoon'
import { NAV_AREAS } from '@/components/Sidebar'
import { authenticatedRoute } from '@/routes/__root'

/**
 * One route per area that does not exist yet.
 *
 * The list is derived from the navigation itself, so a nav entry can never
 * point at a route nobody registered: adding an area to NAV_AREAS marked
 * `comingSoon` produces its placeholder page automatically, and clearing the
 * mark is what replaces the placeholder with the real screen.
 */
export const placeholderRoutes = NAV_AREAS.filter((area) => area.comingSoon).map((area) =>
  createRoute({
    getParentRoute: () => authenticatedRoute,
    path: area.path,
    component: () => <ComingSoon area={area.label} description={area.description} />,
  }),
)
