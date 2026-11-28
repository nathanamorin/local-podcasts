// jest-dom adds custom jest matchers for asserting on DOM nodes.
// allows you to do things like:
// expect(element).toHaveTextContent(/react/i)
// learn more: https://github.com/testing-library/jest-dom
import '@testing-library/jest-dom';

// jsdom (CRA 5 / Jest 27) lacks these browser globals.
import { TextEncoder, TextDecoder } from 'util'
import { webcrypto } from 'crypto'

Object.assign(global, { TextEncoder, TextDecoder })
if (!window.crypto?.getRandomValues) {
  Object.defineProperty(window, 'crypto', { value: webcrypto, configurable: true })
}
