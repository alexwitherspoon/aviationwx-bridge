/**
 * Unit tests for web-api.js
 */
import test from 'node:test';
import assert from 'node:assert';
import { buildBasicAuthHeaders, isConsoleAuthenticated } from './web-api.js';

test('buildBasicAuthHeaders returns no header when username is empty', () => {
    assert.deepEqual(buildBasicAuthHeaders('', 'pass', (u, p) => `Basic ${u}:${p}`), {});
});

test('buildBasicAuthHeaders returns no header when password is empty', () => {
    assert.deepEqual(buildBasicAuthHeaders('user', '', (u, p) => `Basic ${u}:${p}`), {});
});

test('buildBasicAuthHeaders returns the Authorization header for both credentials', () => {
    const headers = buildBasicAuthHeaders('user', 'pass', (u, p) => `Basic ${u}:${p}`);
    assert.deepEqual(headers, { Authorization: 'Basic user:pass' });
});

test('buildBasicAuthHeaders returns no header when encode is missing', () => {
    assert.deepEqual(buildBasicAuthHeaders('user', 'pass'), {});
});

test('isConsoleAuthenticated is true only when both credentials are present', () => {
    assert.strictEqual(isConsoleAuthenticated('user', 'pass'), true);
    assert.strictEqual(isConsoleAuthenticated('', 'pass'), false);
    assert.strictEqual(isConsoleAuthenticated('user', ''), false);
    assert.strictEqual(isConsoleAuthenticated('', ''), false);
});