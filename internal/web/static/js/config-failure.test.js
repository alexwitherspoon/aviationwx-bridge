import { test } from 'node:test';
import assert from 'node:assert/strict';
import { configLoadFailureBanner } from './config-failure.js';

test('failed config load with no dismissal yields an error banner', () => {
    const banner = configLoadFailureBanner({ configLoadFailed: true, dismissed: false });
    assert.equal(banner.id, 'config_load_failed');
    assert.equal(banner.tone, 'error');
    assert.ok(banner.title.length > 0);
    assert.ok(banner.body.length > 0);
});

test('failed config load that the operator dismissed yields no banner', () => {
    const banner = configLoadFailureBanner({ configLoadFailed: true, dismissed: true });
    assert.equal(banner, null);
});

test('a loaded config yields no banner even if a prior failure was not dismissed', () => {
    const banner = configLoadFailureBanner({ configLoadFailed: false, dismissed: false });
    assert.equal(banner, null);
});

test('missing input yields no banner', () => {
    assert.equal(configLoadFailureBanner(), null);
    assert.equal(configLoadFailureBanner({}), null);
});
