/**
 * Unit tests for preview-refresh.js using Node built-in test runner.
 * Run: node --test internal/web/static/js/preview-refresh.test.js
 */
import test from 'node:test';
import assert from 'node:assert';
import { shouldRefreshPreview } from './preview-refresh.js';

function statusWithSuccess(cameraId, lastSuccess, lastCaptureTime) {
    return {
        orchestrator: {
            camera_stats: [
                {
                    camera_id: cameraId,
                    capture_stats: { last_capture_time: lastCaptureTime },
                    last_success: lastSuccess,
                },
            ],
        },
    };
}

test('shouldRefreshPreview returns false when no status', () => {
    const map = new Map();
    assert.strictEqual(shouldRefreshPreview('cam1', map, null), false);
    assert.strictEqual(shouldRefreshPreview('cam1', map, undefined), false);
});

test('shouldRefreshPreview returns false when no orchestrator', () => {
    const map = new Map();
    assert.strictEqual(shouldRefreshPreview('cam1', map, {}), false);
});

test('shouldRefreshPreview returns false when no camera stats', () => {
    const map = new Map();
    assert.strictEqual(shouldRefreshPreview('cam1', map, { orchestrator: {} }), false);
});

test('shouldRefreshPreview returns false when camera not in stats', () => {
    const map = new Map();
    const status = statusWithSuccess('other-cam', '2026-02-20T12:00:00Z', '2026-02-20T12:00:00Z');
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), false);
});

test('shouldRefreshPreview returns false when no last_success', () => {
    const map = new Map();
    const status = {
        orchestrator: {
            camera_stats: [{ camera_id: 'cam1', capture_stats: {} }],
        },
    };
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), false);
});

test('shouldRefreshPreview returns false when last_success is Go zero time (never captured)', () => {
    const map = new Map();
    // last_capture_time advances on failed attempts, but last_success stays at Go's zero time.
    const status = statusWithSuccess('cam1', '0001-01-01T00:00:00Z', '2026-02-20T12:00:00Z');
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), false);
});

test('shouldRefreshPreview returns false when only last_capture_time advances (failed capture)', () => {
    const map = new Map();
    map.set('cam1', new Date('2026-02-20T12:00:00Z').getTime());
    // last_success unchanged, last_capture_time newer: a failed attempt with no new image.
    const status = statusWithSuccess('cam1', '2026-02-20T12:00:00Z', '2026-02-20T12:01:00Z');
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), false);
});

test('shouldRefreshPreview returns true when never displayed (first load)', () => {
    const map = new Map();
    const status = statusWithSuccess('cam1', '2026-02-20T12:00:00Z', '2026-02-20T12:00:00Z');
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), true);
});

test('shouldRefreshPreview returns true when a new successful capture is newer', () => {
    const map = new Map();
    map.set('cam1', new Date('2026-02-20T12:00:00Z').getTime());
    const status = statusWithSuccess('cam1', '2026-02-20T12:01:00Z', '2026-02-20T12:01:00Z');
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), true);
});

test('shouldRefreshPreview returns false when last displayed is same or newer', () => {
    const map = new Map();
    const successTime = new Date('2026-02-20T12:00:00Z').getTime();
    map.set('cam1', successTime);
    const status = statusWithSuccess('cam1', '2026-02-20T12:00:00Z', '2026-02-20T12:00:00Z');
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), false);
});

test('shouldRefreshPreview returns false when last displayed is newer', () => {
    const map = new Map();
    map.set('cam1', new Date('2026-02-20T12:01:00Z').getTime());
    const status = statusWithSuccess('cam1', '2026-02-20T12:00:00Z', '2026-02-20T12:00:00Z');
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), false);
});

test('shouldRefreshPreview handles multiple cameras independently', () => {
    const map = new Map();
    map.set('cam1', new Date('2026-02-20T12:00:00Z').getTime());
    const status = {
        orchestrator: {
            camera_stats: [
                { camera_id: 'cam1', last_success: '2026-02-20T12:00:00Z' },
                { camera_id: 'cam2', last_success: '2026-02-20T12:05:00Z' },
            ],
        },
    };
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), false);
    assert.strictEqual(shouldRefreshPreview('cam2', map, status), true);
});

test('shouldRefreshPreview returns false when last_success is unparseable', () => {
    const map = new Map();
    const status = statusWithSuccess('cam1', 'not-a-date', '2026-02-20T12:00:00Z');
    assert.strictEqual(shouldRefreshPreview('cam1', map, status), false);
});
