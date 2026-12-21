/**
 * Config-load failure banner helper (testable without DOM).
 *
 * A failed /api/config load is an operational error, not an
 * incomplete-config state, so it is modeled here instead of in
 * selectConfigBanners, which stays free of load-failure concerns.
 */

/**
 * @typedef {object} ConfigFailureBanner
 * @property {string} id
 * @property {'error'} tone
 * @property {string} title
 * @property {string} body
 */

/**
 * configLoadFailureBanner returns the dashboard banner shown while the
 * last /api/config load failed and the operator has not dismissed it.
 * Returns null when there is nothing to show.
 *
 * @param {object} [input]
 * @param {boolean} [input.configLoadFailed] whether the last /api/config load failed
 * @param {boolean} [input.dismissed] whether the operator dismissed the banner
 * @returns {ConfigFailureBanner | null}
 */
export function configLoadFailureBanner({ configLoadFailed, dismissed } = {}) {
    if (!configLoadFailed || dismissed) return null;
    return {
        id: 'config_load_failed',
        tone: 'error',
        title: 'Configuration failed to load',
        body: 'The console could not load the bridge configuration, so the settings forms may show default or stale values. Check the bridge service and reload this page.',
    };
}
