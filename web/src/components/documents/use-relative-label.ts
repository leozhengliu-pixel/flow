import { useMemo } from 'react'

import { useI18n } from '@/i18n/i18n'
import { longRelativeParts, useRelativeNow } from './document-relative-time'

const SHORT_KEYS = { minute: '{count}min ago', hour: '{count}h ago', day: '{count}d ago', week: '{count}w ago', month: '{count}mo ago', year: '{count}y ago' } as const
const LONG_UNIT: Record<string, Intl.RelativeTimeFormatUnit> = { minute: 'minute', hour: 'hour', day: 'day', week: 'week', month: 'month', year: 'year' }

/** "just now", "2min ago", "17d ago": the compact form of the line; Chinese reads "2分钟前" through the locale's own units. */
export function useRelativeLabel(value: string) {
  const { locale, t } = useI18n()
  const now = useRelativeNow(value)
  return useMemo(() => {
    const parts = longRelativeParts(value, now)
    if (!parts) return { short: t('just now'), long: t('just now') }
    const long = new Intl.RelativeTimeFormat(locale, { numeric: 'always', style: 'long' }).format(-parts.count, LONG_UNIT[parts.unit])
    if (locale.toLowerCase().startsWith('zh')) return { short: new Intl.RelativeTimeFormat(locale, { numeric: 'always', style: 'short' }).format(-parts.count, LONG_UNIT[parts.unit]), long }
    return { short: t(SHORT_KEYS[parts.unit]).replace('{count}', () => String(parts.count)), long }
  }, [locale, now, t, value])
}
