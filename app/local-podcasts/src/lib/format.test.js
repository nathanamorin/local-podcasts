import { formatClock, formatDuration, formatRemaining, formatPublishDate, htmlToText, sanitizeHtml, episodeLength, imageUrl } from './format'

describe('formatClock', () => {
  it('formats minutes and hours', () => {
    expect(formatClock(65)).toBe('1:05')
    expect(formatClock(3725)).toBe('1:02:05')
  })
  it('treats invalid input as zero', () => {
    expect(formatClock(-5)).toBe('0:00')
    expect(formatClock(NaN)).toBe('0:00')
    expect(formatClock(Infinity)).toBe('0:00')
  })
})

describe('formatDuration / formatRemaining', () => {
  it('formats common lengths', () => {
    expect(formatDuration(0)).toBe('')
    expect(formatDuration(20)).toBe('<1 min')
    expect(formatDuration(42 * 60)).toBe('42 min')
    expect(formatDuration(3600)).toBe('1 hr')
    expect(formatDuration(3900)).toBe('1 hr 5 min')
  })
  it('appends "left" only when there is a duration', () => {
    expect(formatRemaining(600)).toBe('10 min left')
    expect(formatRemaining(0)).toBe('')
  })
})

describe('formatPublishDate', () => {
  it('returns relative labels for recent dates', () => {
    const now = Math.floor(Date.now() / 1000)
    expect(formatPublishDate(0)).toBe('')
    expect(formatPublishDate(now)).toBe('Today')
    expect(formatPublishDate(now - 24 * 3600)).toMatch(/^(Yesterday|Today)$/)
  })
  it('includes the year for dates in earlier years', () => {
    const old = Math.floor(new Date('2001-03-04T12:00:00').getTime() / 1000)
    expect(formatPublishDate(old)).toContain('2001')
  })
})

describe('htmlToText', () => {
  it('decodes entities and keeps line breaks', () => {
    expect(htmlToText('<p>Tom &amp; Jerry</p><p>Next</p>')).toBe('Tom & Jerry\nNext')
    expect(htmlToText('')).toBe('')
  })
})

describe('sanitizeHtml', () => {
  it('drops scripts and unknown attributes but keeps formatting', () => {
    const out = sanitizeHtml('<p onclick="x()">Hi <strong>there</strong></p><script>alert(1)</script>')
    expect(out).toBe('<p>Hi <strong>there</strong></p>')
  })
  it('only keeps http(s) links and hardens them', () => {
    const good = sanitizeHtml('<a href="https://example.com">x</a>')
    expect(good).toContain('href="https://example.com"')
    expect(good).toContain('rel="noopener noreferrer"')
    expect(sanitizeHtml('<a href="javascript:alert(1)">x</a>')).not.toContain('javascript')
  })
})

describe('episodeLength', () => {
  it('ignores byte counts that are implausible as seconds', () => {
    expect(episodeLength({ audio_length_sec: 1800 })).toBe(1800)
    expect(episodeLength({ audio_length_sec: 48000000 })).toBe(0)
    expect(episodeLength(undefined)).toBe(0)
  })
})

it('builds artwork urls', () => {
  expect(imageUrl('abc')).toBe('/podcasts/abc/image')
})
