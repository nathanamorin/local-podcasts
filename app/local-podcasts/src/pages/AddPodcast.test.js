import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Routes, Route } from 'react-router-dom'
import { AddPodcast } from './misc'

const mockReload = jest.fn()
jest.mock('../lib/LibraryContext', () => ({ useLibrary: () => ({ reload: mockReload }) }))
jest.mock('../player/PlayerContext', () => ({ usePlayer: () => ({}) }))

const APPLE = 'https://podcasts.apple.com/us/podcast/the-daily/id1200361736'

function renderPage() {
  return render(
    <MemoryRouter initialEntries={['/podcast/add']}>
      <Routes>
        <Route path="/" element={<div>library home</div>} />
        <Route path="/podcast/add" element={<AddPodcast />} />
      </Routes>
    </MemoryRouter>
  )
}

beforeEach(() => {
  mockReload.mockReset().mockResolvedValue()
  global.fetch = jest.fn()
})

it('advertises both RSS and Apple Podcasts URLs', () => {
  renderPage()
  expect(screen.getByLabelText(/RSS feed or Apple Podcasts URL/i)).toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'Subscribe' })).toBeDisabled()
})

it('submits an Apple Podcasts URL as rss_url and returns to the library', async () => {
  global.fetch.mockResolvedValue({ ok: true })
  renderPage()
  await userEvent.type(screen.getByLabelText(/RSS feed or Apple Podcasts URL/i), `  ${APPLE}  `)
  await userEvent.click(screen.getByRole('button', { name: 'Subscribe' }))

  await waitFor(() => expect(screen.getByText('library home')).toBeInTheDocument())
  expect(global.fetch).toHaveBeenCalledWith('/podcasts', { method: 'POST', body: JSON.stringify({ rss_url: APPLE }) })
  expect(mockReload).toHaveBeenCalled()
})

it('shows an error and re-enables the form when the backend rejects the URL', async () => {
  global.fetch.mockResolvedValue({ ok: false })
  renderPage()
  await userEvent.type(screen.getByLabelText(/RSS feed or Apple Podcasts URL/i), APPLE)
  await userEvent.click(screen.getByRole('button', { name: 'Subscribe' }))

  expect(await screen.findByRole('alert')).toHaveTextContent(/RSS feed or Apple Podcasts URL/)
  expect(screen.getByRole('button', { name: 'Subscribe' })).toBeEnabled()
})
