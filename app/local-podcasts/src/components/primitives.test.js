import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Switch } from './primitives'

it('Switch reflects state and toggles via onChange', async () => {
  const onChange = jest.fn()
  render(<Switch checked={false} onChange={onChange} label="Skip ads" />)
  const sw = screen.getByRole('switch', { name: 'Skip ads' })
  expect(sw).toHaveAttribute('aria-checked', 'false')
  await userEvent.click(sw)
  expect(onChange).toHaveBeenCalledWith(true)
})
