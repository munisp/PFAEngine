import { render, screen, waitFor } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { Api } from '../api'
import Project from './Project'
import type { Session } from '../session'

const session: Session = { memberId: 'm-1', name: 'Ada', phone: '0803', tenantId: 'demo-pfa' }

function fakeApi(): Api {
  const api = {
    retirementProjection: vi.fn(async () => ({
      fromCache: false,
      data: {
        sustainable_monthly_kobo: 15230000,
        depletion_age: 85,
        assumptions: { real_return_bps: 300, inflation_bps: 1500, life_expectancy_years: 85 },
        projection: [
          { year: 2045, age: 60, balance_kobo: 4000000000, annual_draw_kobo: 182760000 },
          { year: 2046, age: 61, balance_kobo: 3800000000, annual_draw_kobo: 182760000 },
        ],
      },
    })),
  }
  return api as unknown as Api
}

describe('Project view (Wetin my pension go be?)', () => {
  it('renders contribution presets, years selector and the result card', async () => {
    const api = fakeApi()
    render(<Project api={api} session={session} locale="en" />)

    expect(screen.getByText('What will my pension be?')).toBeTruthy()
    expect(screen.getByText('₦5k')).toBeTruthy()
    expect(screen.getByText('₦250k')).toBeTruthy()
    expect(screen.getByText('20')).toBeTruthy()

    // Debounced fetch resolves into the result card.
    await waitFor(() => expect(screen.getByText('₦152,300.00')).toBeTruthy(), { timeout: 3000 })
    expect(screen.getByText('Estimated monthly pension')).toBeTruthy()
    // Assumptions footnote with the "no be promise" disclaimer.
    expect(screen.getByText(/Estimates only, not a promise/)).toBeTruthy()
    expect(api.retirementProjection).toHaveBeenCalledWith('m-1', 2500000, 20)
  })

  it('renders the accessible SVG chart with a table fallback', async () => {
    render(<Project api={fakeApi()} session={session} locale="en" />)
    await waitFor(() => expect(screen.getByText('₦152,300.00')).toBeTruthy(), { timeout: 3000 })
    expect(screen.getByRole('img', { name: 'Year-by-year pension balance' })).toBeTruthy()
    expect(screen.getByText('Show the numbers as a table')).toBeTruthy()
  })
})
