const { test, expect } = require('@playwright/test')

const FEED_URL = process.env.E2E_FEED_URL || 'http://fixtures/feed.xml'

test('adds a show from an RSS feed and browses its episodes', async ({ page }) => {
  await page.goto('/podcast/add')
  await expect(page.getByRole('heading', { name: 'Add a Show' })).toBeVisible()

  await page.getByLabel('RSS feed or Apple Podcasts URL').fill(FEED_URL)
  await page.getByRole('button', { name: 'Subscribe' }).click()

  await expect(page).toHaveURL(/\/$/)
  const show = page.getByRole('link', { name: /E2E Fixture Show/ }).first()
  await expect(show).toBeVisible()

  await page.goto('/')
  await page.getByRole('link', { name: /E2E Fixture Show/ }).first().click()
  await expect(page).toHaveURL(/\/podcast\/[^/]+$/)
  await expect(page.getByText('Fixture Episode One').first()).toBeVisible()
  await expect(page.getByText('Fixture Episode Two').first()).toBeVisible()

  await page.getByRole('link', { name: 'Fixture Episode Two' }).first().click()
  await expect(page).toHaveURL(/\/episode\//)
  await expect(page.getByText('The second fixture episode.').first()).toBeVisible()
})

test('submits an Apple Podcasts URL as rss_url to the backend', async ({ page }) => {
  const appleUrl = 'https://podcasts.apple.com/us/podcast/example/id1234567890'
  let body
  await page.route('**/podcasts', async (route) => {
    if (route.request().method() !== 'POST') return route.fallback()
    body = route.request().postDataJSON()
    await route.fulfill({ status: 400, body: 'stubbed' })
  })

  await page.goto('/podcast/add')
  await expect(page.getByText(/Apple Podcasts/).first()).toBeVisible()
  await page.getByLabel('RSS feed or Apple Podcasts URL').fill(appleUrl)
  await page.getByRole('button', { name: 'Subscribe' }).click()

  await expect(page.getByRole('alert')).toContainText('Apple Podcasts URL')
  expect(body).toEqual({ rss_url: appleUrl })
})

test('shows an error for an unreachable feed', async ({ page }) => {
  await page.goto('/podcast/add')
  await page.getByLabel('RSS feed or Apple Podcasts URL').fill('http://fixtures/missing.xml')
  await page.getByRole('button', { name: 'Subscribe' }).click()
  await expect(page.getByRole('alert')).toBeVisible()
})

test('unknown route renders not found', async ({ page }) => {
  await page.goto('/definitely/not/a/page')
  await expect(page.locator('body')).not.toBeEmpty()
})
