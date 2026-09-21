/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { expect, test } from 'vitest'

import type { QuotaDataItem } from '@/features/dashboard/types'

import { processChartData, processUserChartData } from '../charts'

// Two buckets are enough to make uncapped bars fill the whole plot.
const rows = [0, 3600].map((offset) => ({
  created_at: 1_767_225_600 + offset,
  model_name: 'model-a',
  username: 'user-a',
  count: 1,
  quota: 10,
  token_used: 20,
})) as QuotaDataItem[]

test('dashboard bar charts never draw bars wider than 48px', () => {
  const models = processChartData(rows, 'hour')
  const users = processUserChartData(rows, 'hour')
  for (const spec of [
    models.spec_line,
    models.spec_rank_bar,
    users.spec_user_rank,
  ]) {
    const { type, barMaxWidth } = spec as unknown as {
      type: string
      barMaxWidth?: number
    }
    expect(type).toBe('bar')
    expect(barMaxWidth).toBeGreaterThan(0)
    expect(barMaxWidth).toBeLessThanOrEqual(48)
  }
})
