/**
 * AviationWX.org Bridge - Web Console
 * Frontend JavaScript application
 */

// State
let config = null;
/** True when the most recent /api/config load failed; drives the error banner. */
let configLoadFailed = false;
let status = null;
let previousCameraIds = null;
let cameras = [];
let stations = [];
let timeUpdateInterval = null;
/** Unsaved local edits — skip syncing those form sections from the server until Save. */
let timezoneDirty = false;
let webConsoleDirty = false;
let uploadSettingsDirty = false;
let apiLinkDirty = false;
/** Camera add/edit modal: user changed a field since the form was shown. */
let cameraFormDirty = false;
/** Aborts an in-flight Discover SSE when Discover is clicked again. */
let discoverAbort = null;

function shouldSkipHydratingSettingsForms() {
    const fn = window.shouldSkipSettingsHydrate;
    if (typeof fn === 'function') {
        return fn({ timezoneDirty, webConsoleDirty, uploadSettingsDirty, apiLinkDirty });
    }
    return timezoneDirty || webConsoleDirty || uploadSettingsDirty || apiLinkDirty;
}

function shouldWarnBeforeUnload() {
    const fn = window.shouldWarnBeforePageLeave;
    if (typeof fn === 'function') {
        return fn({ timezoneDirty, webConsoleDirty, uploadSettingsDirty, apiLinkDirty, cameraFormDirty });
    }
    return timezoneDirty || webConsoleDirty || uploadSettingsDirty || apiLinkDirty || cameraFormDirty;
}

// Timezone list (IANA timezones for US and common international)
const TIMEZONES = [
    { value: 'America/New_York', label: 'Eastern Time (New York)' },
    { value: 'America/Chicago', label: 'Central Time (Chicago)' },
    { value: 'America/Denver', label: 'Mountain Time (Denver)' },
    { value: 'America/Phoenix', label: 'Arizona (Phoenix)' },
    { value: 'America/Los_Angeles', label: 'Pacific Time (Los Angeles)' },
    { value: 'America/Anchorage', label: 'Alaska (Anchorage)' },
    { value: 'Pacific/Honolulu', label: 'Hawaii (Honolulu)' },
    { value: 'UTC', label: 'UTC' },
    { value: 'Europe/London', label: 'London' },
    { value: 'Europe/Paris', label: 'Paris' },
    { value: 'Europe/Berlin', label: 'Berlin' },
    { value: 'Asia/Tokyo', label: 'Tokyo' },
    { value: 'Asia/Shanghai', label: 'Shanghai' },
    { value: 'Australia/Sydney', label: 'Sydney' },
];

/** Default web console listen port (matches bridge default when unset on disk). */
const DEFAULT_WEB_CONSOLE_PORT = 1229;

// Console credentials live in memory only, so no credential is written to
// sessionStorage or localStorage. A page reload requires signing in again.
let webUsername = '';
let webPassword = '';

function getWebUsername() {
    return webUsername;
}

function setWebUsername(username) {
    webUsername = String(username);
}

function getWebPassword() {
    return webPassword;
}

function setWebPassword(password) {
    webPassword = String(password);
}

function clearWebAuth() {
    webUsername = '';
    webPassword = '';
}

function isAuthenticated() {
    const check = window.isConsoleAuthenticated;
    if (typeof check !== 'function') {
        return Boolean(getWebUsername() && getWebPassword());
    }
    return check(getWebUsername(), getWebPassword());
}

function authHeaders() {
    const build = window.buildBasicAuthHeaders;
    if (typeof build !== 'function') {
        return {};
    }
    return build(getWebUsername(), getWebPassword(), window.encodeBasicAuthHeader);
}

function showLoginError(message) {
    const el = document.getElementById('loginError');
    if (!el) return;
    el.textContent = message;
    el.style.display = 'block';
}

function hideLoginError() {
    const el = document.getElementById('loginError');
    if (el) el.style.display = 'none';
}

function showLoginScreen() {
    // Make the app inert so keyboard Tab cannot reach controls hidden behind the
    // overlay, and move focus into the login form.
    const app = document.getElementById('app');
    if (app) app.setAttribute('inert', '');
    const el = document.getElementById('loginScreen');
    if (el) el.style.display = 'flex';
    setSignOutVisible(false);
    const username = document.getElementById('loginUsername');
    if (username) username.focus();
}

function hideLoginScreen() {
    const app = document.getElementById('app');
    if (app) app.removeAttribute('inert');
    const el = document.getElementById('loginScreen');
    if (el) el.style.display = 'none';
}

function setSignOutVisible(visible) {
    const el = document.getElementById('signOutLink');
    if (el) el.style.display = visible ? 'inline' : 'none';
}

/** Probe the console auth with entered credentials. Returns the HTTP status (0 on network error). */
async function probeAuthWith(username, password) {
    try {
        const encode = window.encodeBasicAuthHeader;
        const headers = encode ? { Authorization: encode(username, password) } : {};
        const res = await fetch('/api/status', {
            credentials: 'same-origin',
            headers,
        });
        return res.status;
    } catch {
        return 0;
    }
}

let loginResolve = null;

/** Show the login form and resolve only after a successful sign-in. */
function showLoginAndWait() {
    showLoginScreen();
    hideLoginError();
    return new Promise((resolve) => {
        loginResolve = resolve;
    });
}

let loginInFlight = false;

async function handleLoginSubmit(event) {
    event.preventDefault();
    if (loginInFlight) return;
    const username = document.getElementById('loginUsername').value.trim();
    const password = document.getElementById('loginPassword').value;
    if (!username || !password) {
        showLoginError('Enter a username and password');
        return;
    }
    loginInFlight = true;
    hideLoginError();
    const status = await probeAuthWith(username, password);
    loginInFlight = false;
    if (status !== 401 && status !== 429 && status > 0) {
        // Any response other than 401 (or the auth throttle's 429) means the server
        // accepted the credentials; a degraded status (e.g. 503) must not block
        // console access. Persist only after the probe so a failed attempt leaves
        // nothing behind.
        setWebUsername(username);
        setWebPassword(password);
        hideLoginScreen();
        // Gate now, before the first /api/status resolves: while status is null the
        // gate keeps the app inert, so a stalled initial status cannot leave the
        // console usable with the shipped credential. refreshStatus resolves it.
        updateForcePasswordGate();
        setSignOutVisible(true);
        document.getElementById('loginPassword').value = '';
        if (loginResolve) {
            const resolve = loginResolve;
            loginResolve = null;
            resolve();
        }
        // If the app was already running (session-expiry re-login), leave it
        // running; the gated polling resumes and refreshes the data.
    } else if (status === 401) {
        clearWebAuth();
        showLoginError('Invalid username or password');
    } else if (status === 429) {
        clearWebAuth();
        showLoginError('Too many failed login attempts. Wait a minute and try again.');
    } else {
        clearWebAuth();
        showLoginError('Could not reach the console. Check the connection.');
    }
}

function initLoginForm() {
    const form = document.getElementById('loginForm');
    if (form) {
        form.addEventListener('submit', handleLoginSubmit);
    }
}

function initSignOut() {
    const el = document.getElementById('signOutLink');
    if (el) {
        el.addEventListener('click', (e) => {
            e.preventDefault();
            logout();
        });
    }
}

async function ensureAuth() {
    if (getWebUsername() && getWebPassword()) {
        setSignOutVisible(true);
        return;
    }
    await showLoginAndWait();
}

/** fetch with Basic Auth; on 401 clears cached creds and shows the login form. */
async function fetchWithAuth(url, options = {}) {
    const response = await fetch(url, {
        ...options,
        credentials: 'same-origin',
        headers: {
            ...options.headers,
            ...authHeaders(),
        },
    });
    if (response.status === 401) {
        clearWebAuth();
        // The forced-password gate must not stay up over the login form on a
        // session expiry; app inert is restored by showLoginScreen below.
        hideForcePasswordScreen();
        showLoginScreen();
        showLoginError('Your session expired. Sign in again.');
    }
    return response;
}

function logout() {
    clearWebAuth();
    // Reload to a clean unauthenticated state so no rendered data, previews, or
    // in-flight state survive on the tab.
    window.location.reload();
}

/** Build the web_console PUT payload for a password change. Shared by the settings
 *  form and the forced first-use change so both stay in lockstep. */
function buildWebConsolePayload(password) {
    const wc = { ...((config && config.web_console) || {}) };
    delete wc.username; // The password form must not rewrite the username.
    if (!wc.port || wc.port <= 0) {
        wc.port = DEFAULT_WEB_CONSOLE_PORT;
    }
    return { ...wc, enabled: true, password };
}

function showForcePasswordScreen() {
    const app = document.getElementById('app');
    if (app) app.setAttribute('inert', '');
    const el = document.getElementById('forcePasswordScreen');
    const wasHidden = !el || el.style.display !== 'flex';
    if (el) el.style.display = 'flex';
    setSignOutVisible(false);
    // Focus only on the transition from hidden, so repeated status refreshes
    // while the gate is open do not steal focus from the operator.
    if (wasHidden) {
        const pw = document.getElementById('forcePassword');
        if (pw) pw.focus();
    }
}

function hideForcePasswordScreen() {
    const app = document.getElementById('app');
    if (app) app.removeAttribute('inert');
    const el = document.getElementById('forcePasswordScreen');
    if (el) el.style.display = 'none';
}

function showForcePasswordError(message) {
    const el = document.getElementById('forcePasswordError');
    if (!el) return;
    el.textContent = message;
    el.style.display = 'block';
}

/** Show the forced password-change screen while the default credentials are in use.
 *  Until a status check confirms the password is not the default, keep the console
 *  gated: a status timeout right after login must not leave the console usable with
 *  the shipped credential. Never touches the gate while the login form is up. */
function updateForcePasswordGate() {
    const login = document.getElementById('loginScreen');
    const loginVisible = login && login.style.display === 'flex';
    const decision = window.gateDecision({ loginVisible, status });
    // 'none' leaves the gate and app inert alone: the login overlay already keeps
    // the app inert, and stacking the gate over it would cover the sign-in form.
    window.applyGateDecision(decision, {
        showGate: showForcePasswordScreen,
        hideGate: hideForcePasswordScreen,
    });
}

async function saveForcedPassword(event) {
    event.preventDefault();
    // Keep the entered bytes as the password so it matches what the operator signs
    // in with (the login form does not trim); validate against the trimmed value so
    // the default or a whitespace-only value is still rejected.
    const password = document.getElementById('forcePassword').value;
    const confirm = document.getElementById('forcePasswordConfirm').value;
    if (!password.trim() || !confirm.trim()) {
        showForcePasswordError('Enter and confirm a new password');
        return;
    }
    if (password !== confirm) {
        showForcePasswordError('Passwords do not match');
        return;
    }
    if (password.trim() === 'aviationwx') {
        showForcePasswordError('Choose a password other than the default');
        return;
    }
    if (!config) {
        await loadConfig();
    }
    if (!config) {
        showForcePasswordError('Unable to load settings. Refresh the page and try again.');
        return;
    }
    try {
        await api('/config', {
            method: 'PUT',
            body: JSON.stringify({ web_console: buildWebConsolePayload(password) }),
        });
        document.getElementById('forcePassword').value = '';
        document.getElementById('forcePasswordConfirm').value = '';
        // The old in-memory credentials no longer authenticate, so sign out and
        // let the operator back in with the new password.
        showNotification('Password updated. Sign in with the new password.', 'success');
        logout();
        return;
    } catch (err) {
        showForcePasswordError('Failed to save: ' + (err.message || err));
    }
}

function initForcePasswordForm() {
    const form = document.getElementById('forcePasswordForm');
    if (form) {
        form.addEventListener('submit', saveForcedPassword);
    }
}

/** Object URLs for camera preview <img> tags (Authorization cannot be sent on img src). */
const previewBlobURLs = new Map();

function revokePreviewBlob(cameraId) {
    const old = previewBlobURLs.get(cameraId);
    if (old) {
        URL.revokeObjectURL(old);
        previewBlobURLs.delete(cameraId);
    }
}

/** Drop object URLs for cameras no longer in the active list. */
function prunePreviewBlobs(activeCameraIds) {
    const keep = new Set(activeCameraIds || []);
    for (const id of [...previewBlobURLs.keys()]) {
        if (!keep.has(id)) {
            revokePreviewBlob(id);
        }
    }
}

function applyPreviewBlob(cameraId, objectURL) {
    revokePreviewBlob(cameraId);
    previewBlobURLs.set(cameraId, objectURL);
    document.querySelectorAll(`.camera-preview-img[data-camera-id="${cameraId}"]`).forEach((img) => {
        img.src = objectURL;
        img.style.display = '';
        const placeholder = img.nextElementSibling;
        if (placeholder) {
            placeholder.style.display = 'none';
        }
    });
}

function showPreviewUnavailable(cameraId) {
    document.querySelectorAll(`.camera-preview-img[data-camera-id="${cameraId}"]`).forEach((img) => {
        img.removeAttribute('src');
        img.style.display = 'none';
        const placeholder = img.nextElementSibling;
        if (placeholder) {
            placeholder.style.display = 'flex';
        }
    });
}

/** Load preview via authenticated fetch so the browser never prompts Basic Auth for <img>. */
async function loadAuthenticatedPreview(cameraId) {
    try {
        const response = await fetchWithAuth(`/api/cameras/${cameraId}/preview?t=${Date.now()}`);
        if (!response.ok) {
            showPreviewUnavailable(cameraId);
            return;
        }
        const blob = await response.blob();
        applyPreviewBlob(cameraId, URL.createObjectURL(blob));
    } catch (err) {
        console.log(`Failed to load preview for ${cameraId}:`, err);
        showPreviewUnavailable(cameraId);
    }
}

function hydratePreviewImages() {
    const cameraIds = new Set();
    document.querySelectorAll('.camera-preview-img[data-camera-id]').forEach((img) => {
        const id = img.dataset.cameraId;
        if (id) cameraIds.add(id);
    });
    cameraIds.forEach((cameraId) => {
        loadAuthenticatedPreview(cameraId);
    });
}

// Initialize application
document.addEventListener('DOMContentLoaded', async () => {
    setupNavigation();
    populateTimezones();
    initLoginForm();
    initForcePasswordForm();
    initSignOut();
    await ensureAuth();
    await refreshStatus();
    await loadConfig();
    await loadCameras();
    await loadStations();
    startTimeUpdates();
    startAutoRefresh(); // Auto-refresh dashboard every second
    startLiveLogs();    // Start live log streaming
    
    // Check for first run (dismissible welcome)
    updateSetupBanner();
    renderConfigBanners();

    document.addEventListener('input', markCameraFormDirtyIfNeeded, true);
    document.addEventListener('change', markCameraFormDirtyIfNeeded, true);

    window.addEventListener('beforeunload', (e) => {
        if (shouldWarnBeforeUnload()) {
            e.preventDefault();
            e.returnValue = '';
        }
    });
});

// Navigation
function setupNavigation() {
    const links = document.querySelectorAll('.nav-link');
    links.forEach(link => {
        link.addEventListener('click', (e) => {
            e.preventDefault();
            const section = link.dataset.section;
            showSection(section);
        });
    });
    
    // Handle hash navigation
    if (window.location.hash) {
        const section = window.location.hash.slice(1);
        showSection(section);
    }
}

function showSection(sectionId) {
    // Update nav
    document.querySelectorAll('.nav-link').forEach(link => {
        link.classList.toggle('active', link.dataset.section === sectionId);
    });
    
    // Update sections
    document.querySelectorAll('.section').forEach(section => {
        section.classList.toggle('active', section.id === sectionId);
    });
    
    // Load section-specific data
    if (sectionId === 'settings') {
        loadGlobalSettings();
        loadAPILinkSettings();
        loadUploadSshKeys();
    }
    if (sectionId === 'weather') {
        loadStations();
        updateStationsDisplay();
    }
    
    // Update URL
    window.location.hash = sectionId;
}

// API calls
async function api(endpoint, options = {}) {
    const url = `/api${endpoint}`;
    const response = await fetchWithAuth(url, {
        ...options,
        headers: {
            'Content-Type': 'application/json',
            ...options.headers,
        },
    });

    if (!response.ok) {
        const error = await response.text();
        let parsed = null;
        try {
            parsed = JSON.parse(error);
        } catch {
            // Non-JSON error bodies are common; fall through to raw text / status.
        }
        if (parsed && parsed.error) {
            throw new Error(parsed.error);
        }
        throw new Error(error || `HTTP ${response.status}`);
    }

    return response.json();
}

/** @returns {Promise<boolean>} true when status was loaded */
async function refreshStatus() {
    try {
        status = await api('/status');
        updateStatusDisplay();
        updateForcePasswordGate();
        const dot = document.getElementById('statusDot');
        dot.classList.remove('error');
        dot.classList.add('connected');
        document.getElementById('statusText').textContent = 'Connected';
        updateSetupBanner();
        renderConfigBanners();
        return true;
    } catch (err) {
        console.error('Failed to fetch status:', err);
        const dot = document.getElementById('statusDot');
        dot.classList.remove('connected');
        dot.classList.add('error');
        document.getElementById('statusText').textContent = 'Disconnected';
        // Without a status we cannot confirm the password is not the default, so
        // keep the console gated until a later refresh resolves it.
        updateForcePasswordGate();
        return false;
    }
}

/** Loads global config from the API (required for settings UI and form defaults). */
async function loadConfig() {
    try {
        config = await api('/config');
        configLoadFailed = false;
        // A successful load ends the failure; reset the dismiss so a later
        // failure shows the banner again.
        setConfigFailureDismissed(false);
        // Hydrate sections independently so one dirty form does not block others.
        if (!timezoneDirty && !webConsoleDirty && !uploadSettingsDirty) {
            loadGlobalSettings();
        } else {
            updateSettingsUnsavedHints();
        }
        loadAPILinkSettings();
        renderConfigBanners();
    } catch (err) {
        console.error('Failed to load config:', err);
        configLoadFailed = true;
        renderConfigBanners();
    }
}

async function loadCameras() {
    try {
        cameras = await api('/cameras');
        const cameraIds = cameras.map((c) => c.id).sort().join(',');
        const camerasChanged = previousCameraIds !== cameraIds;
        previousCameraIds = cameraIds;

        if (camerasChanged) {
            updateCameraList();
            updateCameraOverview();
            renderConfigBanners();
        } else {
            updateCameraListStatus();
            updateCameraOverviewStatus();
        }
    } catch (err) {
        console.error('Failed to load cameras:', err);
    }
}

async function loadStations() {
    try {
        stations = await api('/stations');
        updateStationsDisplay();
        renderConfigBanners();
    } catch (err) {
        console.error('Failed to load stations:', err);
    }
}

// Status display
function updateStatusDisplay() {
    if (!status) return;
    
    // Update version display
    if (status.version) {
        const versionEl = document.getElementById('appVersion');
        const updateChannel = status.update_channel || 'latest';
        const channelBadge = updateChannel === 'edge' 
            ? '<span style="background: #f59e0b; color: #000; padding: 2px 6px; border-radius: 4px; font-size: 0.75em; margin-left: 4px;">EDGE</span>'
            : '<span style="background: #10b981; color: #fff; padding: 2px 6px; border-radius: 4px; font-size: 0.75em; margin-left: 4px;">LATEST</span>';
        versionEl.innerHTML = `v${status.version} ${channelBadge}`;
        const localTag = status.configured_image_tag || status.last_known_good;
        if (localTag && localTag !== status.version) {
            const tagNote = document.createElement('span');
            tagNote.style.opacity = '0.85';
            tagNote.style.fontSize = '0.85em';
            tagNote.textContent = ` (tag: ${localTag})`;
            versionEl.appendChild(tagNote);
        }
    }
    
    // Update available notification
    if (status.update && status.update.update_available) {
        const updateLink = document.getElementById('updateAvailable');
        updateLink.style.display = 'inline-block';
        const labelFn = window.updateBannerLabel;
        updateLink.textContent = typeof labelFn === 'function'
            ? labelFn(status.update.latest_version, status.self_update_enabled)
            : `Update to ${status.update.latest_version}`;
        updateLink.onclick = (e) => {
            e.preventDefault();
            const canApply = window.canApplyUpdateFromUI?.(status.self_update_enabled) ?? false;
            if (canApply) {
                showUpdateDialog(status.update);
            } else {
                showManualUpdateDialog(status.update);
            }
        };
    } else {
        document.getElementById('updateAvailable').style.display = 'none';
    }
    
    // Update basic stats
    document.getElementById('statCameras').textContent = status.cameras || 0;
    
    // Update timezone selector from server unless the user has unsaved edits
    if (status.timezone && !timezoneDirty) {
        document.getElementById('timezone').value = status.timezone;
    }
    
    // Update queue count
    document.getElementById('statQueue').textContent = status.queued_images || 0;
    
    // Update NTP status
    if (status.time_health) {
        document.getElementById('statNTP').textContent = status.time_health.healthy ? 'OK' : 'WARN';
    } else {
        document.getElementById('statNTP').textContent = '--';
    }
    
    // Update uploads today (if available)
    document.getElementById('statUploads').textContent = status.uploads_today || 0;
    
    // Update system resources display
    updateSystemResourcesDisplay(status.system, status.queued_images);

    updateAPILinkStatusPanel(status.api_link);
    updateStationsDisplay();
}

function updateStationsDisplay() {
    const listEl = document.getElementById('stationList');
    const logEl = document.getElementById('stationPayloadLog');
    if (!listEl || !logEl) {
        return;
    }

    const runtimeById = {};
    (status?.weather?.stations || []).forEach((st) => {
        runtimeById[st.id] = st;
    });
    const ageFn = window.formatObservationAge || ((iso) => iso || 'never');
    const rawFn = window.formatRawPayload || ((raw) => (raw == null ? '' : JSON.stringify(raw, null, 2)));

    if (!stations || stations.length === 0) {
        listEl.innerHTML = `
            <div class="empty-state">
                <p>No weather stations configured yet</p>
                <button class="btn btn-primary" onclick="showAddStation()">Add Station</button>
            </div>`;
    } else {
        listEl.innerHTML = stations.map((cfg) => {
            const rt = runtimeById[cfg.id] || {};
            const lanOk = Boolean(rt.lan_ok);
            const isInterceptor = cfg.type === 'http_interceptor';
            const isEcowitt = cfg.type === 'ecowitt_gateway';
            const isTempest = cfg.type === 'tempest_udp';
            const isWeatherLinkIP = cfg.type === 'davis_weatherlink_ip';
            const isMqtt = cfg.type === 'mqtt';
            const isGill = cfg.type === 'gill_ascii';
            const needsTxid = cfg.type === 'davis_weatherlink_live' && (cfg.txid == null || cfg.txid === '');
            let lanLabel = 'Offline';
            let lanClass = 'error';
            if (needsTxid) {
                lanLabel = 'Needs transmitter';
                lanClass = 'degraded';
            } else if (rt.degraded) {
                lanLabel = 'Degraded';
                lanClass = 'degraded';
            } else if (lanOk) {
                lanLabel = 'Online';
                lanClass = 'active';
            } else if (!rt.last_poll_at) {
                lanLabel = isInterceptor ? 'Waiting for POST' : 'Starting';
                lanClass = 'degraded';
            }
            const observed = rt.last_observed_at || '';
            const age = ageFn(observed);
            const err = rt.last_poll_error ? `<div class="station-error">${escapeHtml(rt.last_poll_error)}</div>` : '';
            const host = cfg.host
                ? escapeHtml(cfg.host)
                : (cfg.listen_addr ? `bind ${escapeHtml(cfg.listen_addr)}` : (isMqtt ? escapeHtml(cfg.broker_url || '—') : '—'));
            const typeLabel = cfg.type === 'davis_weatherlink_live'
                ? 'Davis WeatherLink Live'
                : (isInterceptor
                    ? 'HTTP Interceptor (WU)'
                    : (isEcowitt ? 'Ecowitt / Ambient Gateway' : (isTempest ? 'Tempest UDP' : (isWeatherLinkIP ? 'Davis WeatherLinkIP' : (isMqtt ? 'MQTT Subscriber' : (isGill ? 'Gill ASCII Stream' : escapeHtml(cfg.type || 'Station')))))));
            const txidLabel = isInterceptor
                ? (cfg.listen_path ? escapeHtml(cfg.listen_path) : 'WU path')
                : (isEcowitt
                    ? 'LAN HTTP'
                    : (isTempest
                        ? (cfg.serial_number ? `device ${escapeHtml(cfg.serial_number)}` : 'all devices')
                        : (isWeatherLinkIP
                            ? 'TCP 22222'
                            : (isMqtt
                                ? (cfg.topic ? `topic ${escapeHtml(cfg.topic)}` : 'no topic')
                                : (isGill ? 'ASCII stream'
                                    : (cfg.txid != null ? `Transmitter ${escapeHtml(String(cfg.txid))}` : 'No transmitter'))))));
            return `
            <div class="station-card" data-station-id="${escapeHtml(cfg.id)}">
                <div class="station-card-header">
                    <div>
                        <h3>${escapeHtml(cfg.name || cfg.id)}</h3>
                        <div class="station-card-meta" style="margin-top:0.35rem">
                            <span>${typeLabel}</span>
                            <span>${host}</span>
                            <span>${txidLabel}</span>
                            <span>Last reading: ${escapeHtml(age)}</span>
                            ${cfg.enabled === false ? '<span class="status-badge">Paused</span>' : ''}
                        </div>
                    </div>
                    <div class="station-card-actions">
                        <span class="status-badge ${lanClass}">${lanLabel}</span>
                        <button class="btn btn-sm" onclick="editStation('${escapeHtml(cfg.id)}')">Edit</button>
                        <button class="btn btn-sm btn-danger" onclick="deleteStation('${escapeHtml(cfg.id)}')">Delete</button>
                    </div>
                </div>
                ${err}
            </div>`;
        }).join('');
    }

    const payloads = status?.weather?.recent_payloads || [];
    if (payloads.length === 0) {
        logEl.innerHTML = `<div class="empty-state"><p>No observations yet</p></div>`;
        return;
    }

    logEl.innerHTML = payloads.map((entry) => {
        const lan = entry.lan_ok ? 'Online' : 'Unreachable';
        const lanClass = entry.lan_ok ? 'active' : 'error';
        const age = ageFn(entry.observed_at);
        const posted = entry.posted === true ? ' · sent to aviationwx.org' : (entry.posted === false ? ' · send failed' : '');
        const msg = entry.message ? `<div class="station-error">${escapeHtml(entry.message)}</div>` : '';
        const raw = entry.raw != null
            ? `<pre class="station-raw-payload">${escapeHtml(rawFn(entry.raw))}</pre>`
            : `<div class="form-help">No observation data</div>`;
        return `
        <div class="station-payload-entry">
            <div class="station-payload-meta">
                <span class="status-badge ${lanClass}">${lan}</span>
                <span class="station-payload-id">${escapeHtml(entry.station_id || '')}</span>
                <span>${escapeHtml(age)}</span>
                <span>${escapeHtml(posted)}</span>
            </div>
            ${msg}
            ${raw}
        </div>`;
    }).join('');
}

function showAddStation() {
    showModal('Add Weather Station', getStationFormHtml());
}

function editStation(id) {
    const st = stations.find((s) => s.id === id);
    if (!st) return;
    showModal('Edit Weather Station', getStationFormHtml(st));
}

function getStationFormHtml(st = null) {
    const isEdit = st !== null;
    const typ = st?.type || 'davis_weatherlink_live';
    const poll = st?.poll_interval_seconds || (typ === 'davis_weatherlink_ip' ? 60 : 10);
    const txid = st?.txid != null ? String(st.txid) : '';
    const isInterceptor = typ === 'http_interceptor';
    const isEcowitt = typ === 'ecowitt_gateway';
    const isTempest = typ === 'tempest_udp';
    const isWeatherLinkIP = typ === 'davis_weatherlink_ip';
    const isMqtt = typ === 'mqtt';
    const isGill = typ === 'gill_ascii';
    const pollFloor = isWeatherLinkIP ? 60 : 10;
    const showHostPoll = !isInterceptor && !isTempest && !isMqtt && !isGill;
    const showTxid = typ === 'davis_weatherlink_live';
    const listenAddr = st?.listen_addr || '0.0.0.0:8090';
    const listenPath = st?.listen_path || '/weatherstation/updateweatherstation.php';
    const dialect = st?.dialect || 'wunderground';
    const tempestListenAddr = st?.listen_addr || '0.0.0.0:50222';
    const serialNumber = st?.serial_number || '';
    const brokerUrl = st?.broker_url || '';
    const topic = st?.topic || '';
    const username = st?.username || '';
    const passwordSet = Boolean(st?.password_set);
    const gillHost = st?.host || '';
    const hostHelp = isEcowitt
        ? 'Prefer a static IP. Discover probes GET /get_livedata_info on your LAN (/24-/30). Point the wind vane true north. Missing gateway time (common_list 0x18) skips weather upload.'
        : (isWeatherLinkIP
            ? 'Prefer a static IP. The bridge speaks the Vantage serial protocol over raw TCP port 22222 (no HTTP and no network discovery). Point the wind vane true north.'
            : 'Prefer a static IP or reserved hostname. Enter the address manually, or use Discover to find Davis stations on your network (IPv4 scan). Point the wind vane true north.');
    return `
        <form id="stationForm" onsubmit="saveStation(event, ${isEdit ? `'${st.id}'` : 'null'})">
            <input type="hidden" id="stId" value="${escapeHtml(st?.id || '')}">
            <div class="form-section">
                <div class="form-section-title">Station</div>
                <div class="form-group">
                    <label for="stName">Display Name</label>
                    <input type="text" id="stName" class="form-control" required
                           value="${escapeHtml(st?.name || '')}"
                           placeholder="e.g., Scappoose Davis">
                    <p class="form-help">
                        ${isEdit
        ? `Station id <code>${escapeHtml(st.id)}</code> is fixed after creation. Share this id with aviationwx.org if they need to enable the station on your airport page.`
        : 'A unique station id is created from this name.'}
                    </p>
                </div>
                <div class="form-group">
                    <label for="stType">Type</label>
                    <select id="stType" class="form-control" required onchange="onStationTypeChange()">
                        <option value="davis_weatherlink_live" ${typ === 'davis_weatherlink_live' ? 'selected' : ''}>Davis WeatherLink Live (LAN)</option>
                        <option value="ecowitt_gateway" ${typ === 'ecowitt_gateway' ? 'selected' : ''}>Ecowitt / Ambient Gateway (LAN)</option>
                        <option value="tempest_udp" ${typ === 'tempest_udp' ? 'selected' : ''}>WeatherFlow Tempest (UDP)</option>
                        <option value="davis_weatherlink_ip" ${typ === 'davis_weatherlink_ip' ? 'selected' : ''}>Davis WeatherLinkIP (legacy LAN)</option>
                        <option value="mqtt" ${typ === 'mqtt' ? 'selected' : ''}>MQTT Subscriber (LAN)</option>
                        <option value="gill_ascii" ${typ === 'gill_ascii' ? 'selected' : ''}>Gill ASCII Stream (LAN)</option>
                        <option value="http_interceptor" ${typ === 'http_interceptor' ? 'selected' : ''}>HTTP Interceptor (Weather Underground)</option>
                    </select>
                </div>
                <div id="stationDavisFields" ${showHostPoll ? '' : 'hidden'}>
                    <div class="form-group">
                        <label for="stHost">Host (IP or hostname)</label>
                        <input type="text" id="stHost" class="form-control"
                               value="${escapeHtml(st?.host || '')}"
                               placeholder="192.168.1.50"
                               ${showHostPoll ? 'required' : ''}>
                        <p class="form-help" id="stHostHelp">${hostHelp}</p>
                    </div>
                    <div class="form-group" id="stationDiscoverRow" ${isWeatherLinkIP ? 'hidden' : ''}>
                        <label for="stDiscoverSubnet">Discover network (CIDR)</label>
                        <div class="form-row" style="align-items:flex-end;gap:var(--space-sm)">
                            <div style="flex:1">
                                <input type="text" id="stDiscoverSubnet" class="form-control"
                                       placeholder="192.168.1.0/24"
                                       value="${escapeHtml(loadDiscoverSubnet())}">
                            </div>
                            <button type="button" class="btn" onclick="discoverStations()">Discover</button>
                        </div>
                        <p class="form-help">Enter your LAN subnet for Discover (IPv4 /24 to /30), for example 192.168.1.0/24. Hostname discovery is best-effort.</p>
                        <div id="stationDiscoverResult" class="camera-test-result" style="margin-top:var(--space-sm)"></div>
                    </div>
                    <div class="form-group">
                        <label for="stPoll">Poll interval (seconds)</label>
                        <input type="number" id="stPoll" class="form-control" min="${pollFloor}" max="3600" value="${poll}">
                        <p class="form-help">How often to read the station. Minimum ${pollFloor} seconds.</p>
                    </div>
                </div>
                <div id="stationMqttFields" ${isMqtt ? '' : 'hidden'}>
                    <div class="form-group">
                        <label for="stBrokerUrl">Broker URL</label>
                        <input type="text" id="stBrokerUrl" class="form-control"
                               value="${escapeHtml(brokerUrl)}"
                               placeholder="tcp://192.168.1.50:1883"
                               ${isMqtt ? 'required' : ''}>
                        <p class="form-help">MQTT broker tcp://host:port (port 1883 default) or tls://host:port (port 8883 default).</p>
                    </div>
                    <div class="form-group">
                        <label for="stTopic">Topic</label>
                        <input type="text" id="stTopic" class="form-control"
                               value="${escapeHtml(topic)}"
                               placeholder="weather/station1"
                               ${isMqtt ? 'required' : ''}>
                        <p class="form-help">Single topic the station publishes JSON weather to. Wildcard filters (+, #) are not allowed.</p>
                    </div>
                    <div class="form-group">
                        <label for="stUsername">Username (optional)</label>
                        <input type="text" id="stUsername" class="form-control" value="${escapeHtml(username)}">
                    </div>
                    <div class="form-group">
                        <label for="stPassword">Password (optional)</label>
                        <input type="password" id="stPassword" class="form-control" placeholder="${passwordSet ? 'set' : ''}">
                        <p class="form-help">Leave blank to keep the current password. Not shown after saving.</p>
                    </div>
                </div>
                <div id="stationGillFields" ${isGill ? '' : 'hidden'}>
                    <div class="form-group">
                        <label for="stGillHost">Stream host:port</label>
                        <input type="text" id="stGillHost" class="form-control"
                               value="${escapeHtml(gillHost)}"
                               placeholder="192.168.1.80:8023"
                               ${isGill ? 'required' : ''}>
                        <p class="form-help">TCP endpoint of the serial-to-TCP bridge in front of the Gill station (MetStream 100 Thru Mode defaults to port 8023; port 8023 is assumed when you enter a host without one). The bridge holds the stream and reads frames at the station's own rate. Set the station clock to UTC (TZOFFSET +00.00 or GPS autotime); a frame with no valid time skips the upload. The stream is passive, so there is no Discover: enter the address manually.</p>
                    </div>
                </div>
                <div id="stationInterceptorFields" ${isInterceptor ? '' : 'hidden'}>
                    <div class="form-group">
                        <label for="stListenAddr">Listen address</label>
                        <input type="text" id="stListenAddr" class="form-control"
                               value="${escapeHtml(listenAddr)}"
                               placeholder="0.0.0.0:8090"
                               ${isInterceptor ? 'required' : ''}>
                        <p class="form-help">Bind host:port for Weather Underground-style POSTs/GETs. Firewall this port to the LAN. Point the wind vane true north.</p>
                    </div>
                    <div class="form-group">
                        <label for="stListenPath">Listen path</label>
                        <input type="text" id="stListenPath" class="form-control"
                               value="${escapeHtml(listenPath)}"
                               placeholder="/weatherstation/updateweatherstation.php"
                               ${isInterceptor ? 'required' : ''}>
                        <p class="form-help">Exact URL path devices post to. Discovery is not available for interceptor stations (devices push to the bridge).</p>
                    </div>
                    <div class="form-group">
                        <label for="stDialect">Dialect</label>
                        <select id="stDialect" class="form-control">
                            <option value="wunderground" ${dialect === 'wunderground' ? 'selected' : ''}>Weather Underground</option>
                        </select>
                    </div>
                </div>
                <div id="stationTempestFields" ${isTempest ? '' : 'hidden'}>
                    <div class="form-group">
                        <label for="stTempestListenAddr">Listen address (UDP)</label>
                        <input type="text" id="stTempestListenAddr" class="form-control"
                               value="${escapeHtml(tempestListenAddr)}"
                               placeholder="0.0.0.0:50222"
                               ${isTempest ? 'required' : ''}>
                        <p class="form-help">UDP bind host:port the Tempest hub broadcasts to (default 50222). Firewall this port to the LAN.</p>
                    </div>
                    <div class="form-group">
                        <label for="stSerialNumber">Serial number (optional)</label>
                        <input type="text" id="stSerialNumber" class="form-control"
                               value="${escapeHtml(serialNumber)}"
                               placeholder="ST-00000512">
                        <p class="form-help">Leave blank to accept all devices on this bind; set a device serial to filter one station to one device.</p>
                    </div>
                </div>
                <div class="form-group">
                    <label>
                        <input type="checkbox" id="stEnabled" ${st?.enabled !== false ? 'checked' : ''}>
                        Enabled
                    </label>
                </div>
            </div>
            <div id="stationTxidSection" class="form-section" ${showTxid ? '' : 'hidden'}>
                <div class="form-section-title">Transmitter</div>
                <p class="form-help">Run Test poll, then choose which sensor transmitter to use. Required for ongoing readings.</p>
                <div class="form-group">
                    <label for="stTxid">Transmitter</label>
                    <select id="stTxid" class="form-control">
                        <option value="">— Select after Test poll —</option>
                        ${txid !== '' ? `<option value="${escapeHtml(txid)}" selected>Transmitter ${escapeHtml(txid)}</option>` : ''}
                    </select>
                </div>
            </div>
            <div id="stationTestResult" class="camera-test-result"></div>
            <div class="modal-actions">
                <button type="button" class="btn" id="stationTestBtn"
                        onclick="testStationPoll()">${isInterceptor ? 'Test receive' : 'Test poll'}</button>
                <button type="button" class="btn" onclick="closeModal()">Cancel</button>
                <button type="submit" class="btn btn-primary">Save</button>
            </div>
        </form>
    `;
}

function onStationTypeChange() {
    const typ = document.getElementById('stType')?.value || 'davis_weatherlink_live';
    const isInterceptor = typ === 'http_interceptor';
    const isDavis = typ === 'davis_weatherlink_live';
    const isTempest = typ === 'tempest_udp';
    const isWeatherLinkIP = typ === 'davis_weatherlink_ip';
    const isMqtt = typ === 'mqtt';
    const isGill = typ === 'gill_ascii';
    const davis = document.getElementById('stationDavisFields');
    const discoverRow = document.getElementById('stationDiscoverRow');
    const interceptor = document.getElementById('stationInterceptorFields');
    const tempest = document.getElementById('stationTempestFields');
    const mqtt = document.getElementById('stationMqttFields');
    const gill = document.getElementById('stationGillFields');
    const txid = document.getElementById('stationTxidSection');
    const testBtn = document.getElementById('stationTestBtn');
    const host = document.getElementById('stHost');
    const hostHelp = document.getElementById('stHostHelp');
    const listenAddr = document.getElementById('stListenAddr');
    const listenPath = document.getElementById('stListenPath');
    const poll = document.getElementById('stPoll');
    const brokerUrl = document.getElementById('stBrokerUrl');
    const topic = document.getElementById('stTopic');
    const gillHost = document.getElementById('stGillHost');
    if (davis) davis.hidden = isInterceptor || isTempest || isMqtt || isGill;
    if (discoverRow) discoverRow.hidden = isWeatherLinkIP;
    if (interceptor) interceptor.hidden = !isInterceptor;
    if (tempest) tempest.hidden = !isTempest;
    if (mqtt) mqtt.hidden = !isMqtt;
    if (gill) gill.hidden = !isGill;
    if (txid) txid.hidden = !isDavis;
    if (testBtn) testBtn.textContent = isInterceptor ? 'Test receive' : (isTempest ? 'Test listen' : (isMqtt ? 'Test subscription' : (isGill ? 'Test stream' : 'Test poll')));
    if (host) host.required = !isInterceptor && !isTempest && !isMqtt && !isGill;
    if (listenAddr) listenAddr.required = isInterceptor;
    if (listenPath) listenPath.required = isInterceptor;
    if (poll) {
        const min = isWeatherLinkIP ? 60 : 10;
        poll.min = String(min);
        const current = parseInt(poll.value, 10);
        if (!Number.isFinite(current) || current < min) {
            poll.value = String(min);
        }
    }
    if (brokerUrl) brokerUrl.required = isMqtt;
    if (topic) topic.required = isMqtt;
    if (gillHost) gillHost.required = isGill;
    if (hostHelp) {
        hostHelp.textContent = typ === 'ecowitt_gateway'
            ? 'Prefer a static IP. Discover probes GET /get_livedata_info on your LAN (/24-/30). Point the wind vane true north. Missing gateway time (common_list 0x18) skips weather upload.'
            : (isWeatherLinkIP
                ? 'Prefer a static IP. The bridge speaks the Vantage serial protocol over raw TCP port 22222 (no HTTP and no network discovery). Point the wind vane true north.'
                : 'Prefer a static IP or reserved hostname. Enter the address manually, or use Discover to find Davis stations on your network (IPv4 scan). Point the wind vane true north.');
    }
}

function buildStationConfigFromForm() {
    const name = document.getElementById('stName')?.value?.trim();
    const type = document.getElementById('stType')?.value || 'davis_weatherlink_live';
    if (!name) return null;
    const body = {
        name,
        type,
        enabled: document.getElementById('stEnabled')?.checked === true,
    };
    const id = document.getElementById('stId')?.value?.trim();
    if (id) body.id = id;
    if (type === 'http_interceptor') {
        const listenAddr = document.getElementById('stListenAddr')?.value?.trim();
        const listenPath = document.getElementById('stListenPath')?.value?.trim();
        if (!listenAddr || !listenPath) return null;
        body.listen_addr = listenAddr;
        body.listen_path = listenPath;
        body.dialect = document.getElementById('stDialect')?.value || 'wunderground';
        return body;
    }
    if (type === 'tempest_udp') {
        const listenAddr = document.getElementById('stTempestListenAddr')?.value?.trim();
        if (!listenAddr) return null;
        body.listen_addr = listenAddr;
        body.serial_number = document.getElementById('stSerialNumber')?.value?.trim() || '';
        return body;
    }
    if (type === 'mqtt') {
        const brokerUrl = document.getElementById('stBrokerUrl')?.value?.trim();
        const topic = document.getElementById('stTopic')?.value?.trim();
        if (!brokerUrl || !topic) return null;
        body.broker_url = brokerUrl;
        body.topic = topic;
        const username = document.getElementById('stUsername')?.value?.trim();
        body.username = username;
        const password = document.getElementById('stPassword')?.value;
        if (password) body.password = password;
        return body;
    }
    if (type === 'gill_ascii') {
        const gillHost = document.getElementById('stGillHost')?.value?.trim();
        if (!gillHost) return null;
        body.host = gillHost;
        return body;
    }
    const host = document.getElementById('stHost')?.value?.trim();
    if (!host) return null;
    const poll = parseInt(document.getElementById('stPoll')?.value, 10) || (type === 'davis_weatherlink_ip' ? 60 : 10);
    body.host = host;
    body.poll_interval_seconds = poll;
    if (type === 'davis_weatherlink_live') {
        const txidRaw = document.getElementById('stTxid')?.value;
        if (txidRaw !== '' && txidRaw != null) {
            body.txid = parseInt(txidRaw, 10);
        }
    }
    return body;
}

/** Last Discover CIDR for the station form (session only). */
const DISCOVER_SUBNET_KEY = 'aviationwx_discover_subnet';

function loadDiscoverSubnet() {
    try {
        return sessionStorage.getItem(DISCOVER_SUBNET_KEY) || '';
    } catch {
        return '';
    }
}

function saveDiscoverSubnet(subnet) {
    try {
        const v = String(subnet || '').trim();
        if (v) {
            sessionStorage.setItem(DISCOVER_SUBNET_KEY, v);
        }
    } catch {
        // ignore quota / private mode
    }
}

async function discoverStations() {
    const resultDiv = document.getElementById('stationDiscoverResult');
    const hostInput = document.getElementById('stHost');
    const subnetInput = document.getElementById('stDiscoverSubnet');
    const type = document.getElementById('stType')?.value || 'davis_weatherlink_live';
    const subnet = (subnetInput?.value || '').trim();
    if (!resultDiv) return;

    saveDiscoverSubnet(subnet);

    if (discoverAbort) {
        discoverAbort.abort();
    }
    discoverAbort = new AbortController();
    const signal = discoverAbort.signal;

    resultDiv.innerHTML = `
        <div id="stationDiscoverStatus" class="test-result" style="background: var(--color-bg)">Starting discovery...</div>
        <div id="stationDiscoverProgress" class="discover-progress" hidden>
            <div class="discover-progress-track">
                <div id="stationDiscoverProgressFill" class="discover-progress-fill"></div>
            </div>
            <span id="stationDiscoverProgressLabel" class="discover-progress-label"></span>
        </div>
        <div id="stationDiscoverCandidates"></div>
        <ul id="stationDiscoverNotes" class="form-help" style="margin-top:var(--space-sm)"></ul>`;

    const statusEl = document.getElementById('stationDiscoverStatus');
    const progressEl = document.getElementById('stationDiscoverProgress');
    const progressFill = document.getElementById('stationDiscoverProgressFill');
    const progressLabel = document.getElementById('stationDiscoverProgressLabel');
    const candEl = document.getElementById('stationDiscoverCandidates');
    const notesEl = document.getElementById('stationDiscoverNotes');
    const consume = window.consumeSSEBuffer || ((buf) => ({ events: [], rest: buf }));
    const hostValue = window.discoverHostValue || ((c) => (c?.port && c.port !== 80 ? `${c.host}:${c.port}` : (c?.host || '')));

    let candidateCount = 0;
    let autoFilled = false;
    let probeTotal = 0;

    const updateProgress = (done, total) => {
        if (!progressEl || !progressFill || !progressLabel || !total || total < 1) {
            return;
        }
        probeTotal = total;
        const safeDone = Math.max(0, Math.min(done, total));
        const pct = Math.round((safeDone / total) * 100);
        progressEl.hidden = false;
        progressFill.style.width = `${pct}%`;
        progressLabel.textContent = `${safeDone} / ${total} hosts (${pct}%)`;
    };

    const appendCandidate = (c) => {
        if (!c || !candEl) return;
        candidateCount += 1;
        const hostVal = hostValue(c);
        const ipNote = c.ip && c.ip !== c.host ? ` · ${c.ip}` : '';
        const label =
            (c.name ? c.name + ' · ' : '') + hostVal + ipNote +
            (c.did ? ' · ' + c.did : '') + ' (' + (c.method || '?') + ')';
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'btn btn-sm';
        btn.style.margin = '0.25rem 0.25rem 0 0';
        btn.textContent = `Use ${label}`;
        btn.addEventListener('click', () => {
            if (hostInput) {
                hostInput.value = hostVal;
            }
            btn.classList.add('btn-primary');
        });
        candEl.appendChild(btn);

        if (!autoFilled && candidateCount === 1 && hostInput && !hostInput.value.trim()) {
            hostInput.value = hostVal;
            autoFilled = true;
        }
    };

    const handleEvent = (ev) => {
        if (!ev || !ev.type) return;
        switch (ev.type) {
            case 'phase':
                if (statusEl) {
                    statusEl.className = 'test-result';
                    statusEl.style.background = 'var(--color-bg)';
                    statusEl.textContent = ev.message || ev.phase || 'Searching...';
                }
                if (ev.phase !== 'http_probe' && progressEl && !probeTotal) {
                    progressEl.hidden = true;
                }
                break;
            case 'progress':
                updateProgress(ev.done || 0, ev.total || 0);
                break;
            case 'note':
                if (notesEl && ev.message) {
                    const li = document.createElement('li');
                    li.textContent = ev.message;
                    notesEl.appendChild(li);
                }
                break;
            case 'candidate':
                appendCandidate(ev.candidate);
                if (statusEl && probeTotal === 0) {
                    statusEl.className = 'test-result success';
                    statusEl.textContent = `Found ${candidateCount} candidate(s) so far...`;
                }
                break;
            case 'done':
                if (probeTotal > 0) {
                    updateProgress(probeTotal, probeTotal);
                }
                if (statusEl) {
                    if (candidateCount === 0) {
                        statusEl.className = 'test-result error';
                        statusEl.textContent = 'No stations found';
                    } else {
                        statusEl.className = 'test-result success';
                        statusEl.textContent = `Found ${candidateCount} candidate(s)`;
                    }
                }
                break;
            case 'error':
                if (statusEl) {
                    statusEl.className = 'test-result error';
                    statusEl.textContent = ev.message || 'Discover failed';
                }
                break;
            default:
                break;
        }
    };

    try {
        const response = await fetchWithAuth('/api/test/station-discover', {
            method: 'POST',
            headers: {
                'Content-Type': 'application/json',
                Accept: 'text/event-stream',
            },
            body: JSON.stringify({ type, subnet }),
            signal,
        });
        if (!response.ok) {
            const error = await response.text();
            throw new Error(error || `HTTP ${response.status}`);
        }
        if (!response.body || !response.body.getReader) {
            throw new Error('Streaming response unsupported');
        }

        const reader = response.body.getReader();
        const decoder = new TextDecoder();
        let buffer = '';
        while (true) {
            const { done, value } = await reader.read();
            if (done) {
                break;
            }
            buffer += decoder.decode(value, { stream: true });
            const parsed = consume(buffer);
            buffer = parsed.rest;
            for (const ev of parsed.events || []) {
                handleEvent(ev);
            }
        }
        if (buffer.trim()) {
            const parsed = consume(buffer + '\n\n');
            for (const ev of parsed.events || []) {
                handleEvent(ev);
            }
        }
    } catch (err) {
        if (err && err.name === 'AbortError') {
            return;
        }
        if (statusEl) {
            statusEl.className = 'test-result error';
            statusEl.textContent = err.message || String(err);
        } else {
            resultDiv.innerHTML = `<div class="test-result error">${escapeHtml(err.message || String(err))}</div>`;
        }
    }
}

async function testStationPoll() {
    const resultDiv = document.getElementById('stationTestResult');
    if (!resultDiv) return;
    const body = buildStationConfigFromForm();
    const type = body?.type || document.getElementById('stType')?.value || 'davis_weatherlink_live';
    if (!body) {
        resultDiv.innerHTML = type === 'http_interceptor'
            ? '<div class="test-result error">✗ Name, listen address, and path are required</div>'
            : '<div class="test-result error">✗ Name and host are required</div>';
        return;
    }
    const busyMsg = type === 'http_interceptor'
        ? 'Parsing sample Weather Underground payload...'
        : (type === 'gill_ascii' ? 'Waiting for a stream frame...' : 'Polling LAN station...');
    resultDiv.innerHTML = `<div class="test-result" style="background: var(--color-bg)">${busyMsg}</div>`;
    try {
        const resp = await api('/test/station-poll', {
            method: 'POST',
            body: JSON.stringify(body),
        });
        const result = resp.result || resp;
        if (type === 'http_interceptor') {
            const ageFn = window.formatObservationAge || (() => '');
            const obsNote = result.observed_at
                ? `station time ${result.observed_at} (${ageFn(result.observed_at)})`
                : 'no station timestamp (readings will not upload without dateutc)';
            const listen = result.listen_addr
                ? `${escapeHtml(result.listen_addr)}${result.listen_path ? escapeHtml(result.listen_path) : ''}`
                : '';
            resultDiv.innerHTML = `
            <div class="test-result success">✓ Sample payload parsed · ${escapeHtml(obsNote)}${listen ? ` · ${listen}` : ''}</div>
            ${result.provider_meta?.raw
        ? `<pre class="station-raw-payload">${escapeHtml((window.formatRawPayload || ((r) => JSON.stringify(r, null, 2)))(result.provider_meta.raw))}</pre>`
        : ''}`;
            return;
        }
        const isDavis = type === 'davis_weatherlink_live';
        const transmitters = isDavis ? (result.transmitters || []) : [];
        if (isDavis) {
            const select = document.getElementById('stTxid');
            const prev = select?.value || '';
            if (select) {
                const iss = transmitters.filter((t) => t.data_structure_type === 1 || t.txid);
                const seen = new Set();
                const options = ['<option value="">— Select transmitter —</option>'];
                iss.forEach((t) => {
                    if (seen.has(t.txid)) return;
                    seen.add(t.txid);
                    const label = `Transmitter ${t.txid}` +
                        (t.temp_f != null ? ` · ${t.temp_f}°F` : '') +
                        (t.rx_state != null ? ` · signal ${t.rx_state}` : '');
                    options.push(`<option value="${t.txid}">${escapeHtml(label)}</option>`);
                });
                select.innerHTML = options.join('');
                if (prev && seen.has(Number(prev))) {
                    select.value = prev;
                } else if (seen.size === 1) {
                    select.value = String([...seen][0]);
                }
            }
        }
        const ageFn = window.formatObservationAge || (() => '');
        const isMQTT = type === 'mqtt';
        const isGill = type === 'gill_ascii';
        const obsNote = result.observed_at
            ? (isMQTT
                ? `broker arrival time ${result.observed_at} (${ageFn(result.observed_at)})`
                : `station time ${result.observed_at} (${ageFn(result.observed_at)})`)
            : (isMQTT
                ? 'no message captured (readings will not upload until a message arrives on the topic)'
                : 'no gateway time (readings will not upload until the gateway reports time)');
        const reachableNote = isMQTT
            ? 'Broker subscription OK'
            : isGill
                ? 'Stream connection OK'
                : isDavis
                    ? `Station reachable · ${transmitters.length} transmitter record(s)`
                    : 'Gateway reachable';
        resultDiv.innerHTML = `
            <div class="test-result success">✓ ${reachableNote} · ${escapeHtml(obsNote)}</div>
            ${result.provider_meta?.raw
        ? `<pre class="station-raw-payload">${escapeHtml((window.formatRawPayload || ((r) => JSON.stringify(r, null, 2)))(result.provider_meta.raw))}</pre>`
        : ''}`;
    } catch (err) {
        resultDiv.innerHTML = `<div class="test-result error">✗ ${escapeHtml(err.message)}</div>`;
    }
}

async function saveStation(event, existingId) {
    event.preventDefault();
    const body = buildStationConfigFromForm();
    if (!body) {
        const typ = document.getElementById('stType')?.value || 'davis_weatherlink_live';
        alert(typ === 'http_interceptor'
            ? 'Name, listen address, and path are required'
            : 'Name and host are required');
        return;
    }
    if (body.type === 'davis_weatherlink_live' && body.txid == null) {
        if (!confirm('No transmitter selected. Save anyway? Ongoing readings will wait until you pick one.')) {
            return;
        }
    }
    try {
        if (existingId && existingId !== 'null') {
            await api(`/stations/${existingId}`, {
                method: 'PUT',
                body: JSON.stringify(body),
            });
        } else {
            await api('/stations', {
                method: 'POST',
                body: JSON.stringify(body),
            });
        }
        closeModal();
        await loadStations();
        await refreshStatus();
    } catch (err) {
        alert('Failed to save station: ' + err.message);
    }
}

async function deleteStation(id) {
    if (!confirm('Delete this weather station?')) {
        return;
    }
    try {
        await api(`/stations/${id}`, { method: 'DELETE' });
        await loadStations();
        await refreshStatus();
    } catch (err) {
        alert('Failed to delete station: ' + err.message);
    }
}

// System resources display
function updateSystemResourcesDisplay(system, queueImages) {
    // CPU
    const cpuPercent = system?.cpu_percent || 0;
    const cpuLevel = 'healthy'; // Simple threshold for now
    updateResourceBar('cpu', cpuPercent, cpuLevel, `${cpuPercent.toFixed(0)}%`);
    
    // Memory
    const memPercent = system?.mem_percent || 0;
    const memLevel = 'healthy';
    const memUsed = system?.mem_used_mb || 0;
    updateResourceBar('mem', memPercent, memLevel, `${memPercent.toFixed(0)}%`);
    
    // Queue (use percentage based on some reasonable max)
    const queuePercent = 0; // We'll use count instead
    const queueLevel = 'healthy';
    updateResourceBar('queue', queuePercent, queueLevel, `${queuePercent.toFixed(0)}%`);
    
    // Overall badge
    const badgeEl = document.getElementById('systemOverallBadge');
    if (badgeEl) {
        badgeEl.classList.remove('healthy', 'warning', 'critical');
        badgeEl.classList.add('healthy');
        badgeEl.textContent = 'Healthy';
    }
    
    // Details text
    const detailsEl = document.getElementById('resourceDetailsText');
    if (detailsEl) {
        const uptime = system?.uptime || '--';
        detailsEl.textContent = `CPU: ${cpuPercent.toFixed(0)}% • Memory: ${memUsed.toFixed(0)} MB • Queue: ${queueImages || 0} images`;
    }
}

// Update a single resource bar with level coloring
function updateResourceBar(name, percent, level, valueText) {
    const valueEl = document.getElementById(`${name}Value`);
    const barEl = document.getElementById(`${name}Bar`);
    
    if (valueEl) {
        valueEl.textContent = valueText;
    }
    
    if (barEl) {
        barEl.style.width = `${Math.min(percent, 100)}%`;
        barEl.classList.remove('healthy', 'warning', 'critical');
        barEl.classList.add(level);
    }
}

// Camera displays
function updateCameraOverview() {
    const container = document.getElementById('cameraOverview');
    
    if (cameras.length === 0) {
        container.innerHTML = `
            <div class="empty-state">
                <p>No cameras configured</p>
                <button class="btn btn-primary" onclick="showSection('cameras'); showAddCamera()">Add Camera</button>
            </div>
        `;
        return;
    }
    
    container.innerHTML = cameras.map(cam => {
        // Get camera stats from orchestrator
        let statusBadge = '';
        let nextCaptureInfo = '';
        if (cam.enabled && status && status.orchestrator) {
            const camStats = status.orchestrator.camera_stats?.find(cs => cs.camera_id === cam.id);
            if (camStats) {
                if (camStats.capture_stats?.currently_capturing) {
                    statusBadge = '<span class="status-badge capturing">Capturing</span>';
                } else if (camStats.capture_stats?.next_capture_time) {
                    const nextTime = new Date(camStats.capture_stats.next_capture_time);
                    const now = new Date();
                    const secondsUntil = Math.max(0, Math.floor((nextTime - now) / 1000));
                    nextCaptureInfo = `<span class="next-capture">Next: ${secondsUntil}s</span>`;
                }
                
                // Check for upload issues
                const uploadStats = status.orchestrator.upload_stats;
                if (uploadStats && uploadStats.per_camera_failures) {
                    const failures = uploadStats.per_camera_failures[cam.id] || 0;
                    if (failures > 0) {
                        statusBadge += ` <span class="status-badge error">⚠️ ${failures} upload failures</span>`;
                    }
                }
            }
        }
        
        return `
        <div class="camera-overview-item" data-camera-id="${cam.id}">
            <div class="camera-preview">
                <img alt="${escapeHtml(cam.name)}"
                     class="camera-preview-img"
                     data-camera-id="${cam.id}"
                     style="display:none">
                <span style="display:flex">No Preview</span>
            </div>
            <div class="camera-info">
                <div class="camera-name">${escapeHtml(cam.name)}</div>
                <div class="camera-meta">${escapeHtml(cam.type)} • ${cam.capture_interval_seconds}s interval</div>
                <div class="camera-status-info">${nextCaptureInfo} ${statusBadge}</div>
            </div>
            <div class="camera-status">
                <span class="camera-status-badge ${cam.enabled ? 'active' : 'paused'}">
                    ${cam.enabled ? 'Active' : 'Paused'}
                </span>
            </div>
        </div>
    `}).join('');
    
    hydratePreviewImages();
    startSmoothImageRefresh();
    initLastDisplayedSuccessTimes();
}

function initLastDisplayedSuccessTimes() {
    if (!status?.orchestrator) return;
    status.orchestrator.camera_stats?.forEach((cs) => {
        const t = new Date(cs.last_success).getTime();
        // Skip a camera that never captured (Go zero time) instead of seeding
        // the map with a meaningless negative success timestamp.
        if (t > 0) {
            lastDisplayedSuccessTime.set(cs.camera_id, t);
        }
    });
}

function updateCameraOverviewStatus() {
    if (!status?.orchestrator) return;
    document.querySelectorAll('.camera-overview-item[data-camera-id]').forEach((item) => {
        const cameraId = item.dataset.cameraId;
        const cam = cameras.find((c) => c.id === cameraId);
        if (!cam) return;

        let statusBadge = '';
        let nextCaptureInfo = '';
        const camStats = status.orchestrator.camera_stats?.find((cs) => cs.camera_id === cameraId);
        if (cam.enabled && camStats) {
            if (camStats.capture_stats?.currently_capturing) {
                statusBadge = '<span class="status-badge capturing">Capturing</span>';
            } else if (camStats.capture_stats?.next_capture_time) {
                const nextTime = new Date(camStats.capture_stats.next_capture_time);
                const now = new Date();
                const secondsUntil = Math.max(0, Math.floor((nextTime - now) / 1000));
                nextCaptureInfo = `<span class="next-capture">Next: ${secondsUntil}s</span>`;
            }
            const uploadStats = status.orchestrator.upload_stats;
            if (uploadStats?.per_camera_failures) {
                const failures = uploadStats.per_camera_failures[cameraId] || 0;
                if (failures > 0) {
                    statusBadge += ` <span class="status-badge error">⚠️ ${failures} upload failures</span>`;
                }
            }
        }

        const statusInfo = item.querySelector('.camera-status-info');
        if (statusInfo) {
            statusInfo.innerHTML = `${nextCaptureInfo} ${statusBadge}`;
        }

        const badge = item.querySelector('.camera-status-badge');
        if (badge) {
            badge.textContent = cam.enabled ? 'Active' : 'Paused';
            badge.className = `camera-status-badge ${cam.enabled ? 'active' : 'paused'}`;
        }
    });
}

function updateCameraList() {
    const container = document.getElementById('cameraList');
    prunePreviewBlobs(cameras.map((c) => c.id));

    if (cameras.length === 0) {
        container.innerHTML = `
            <div class="empty-state">
                <p>No cameras configured yet</p>
            </div>
        `;
        return;
    }
    
    container.innerHTML = cameras.map((cam) => {
        const detailsHtml = buildCameraCardDetails(cam);
        return `
        <div class="camera-card" data-camera-id="${cam.id}">
            <div class="camera-card-header">
                <div class="camera-card-title">
                    <span class="camera-status-badge ${cam.enabled ? 'active' : 'paused'}">
                        ${cam.enabled ? 'Active' : 'Paused'}
                    </span>
                    <h3>${escapeHtml(cam.name)}</h3>
                </div>
                <div class="camera-card-actions">
                    <button class="btn btn-sm" onclick="editCamera('${cam.id}')">Edit</button>
                    <button class="btn btn-sm btn-danger" onclick="deleteCamera('${cam.id}')">Delete</button>
                </div>
            </div>
            <div class="camera-card-body">
                <div class="camera-card-preview">
                    <img alt="${escapeHtml(cam.name)}"
                         class="camera-preview-img"
                         data-camera-id="${cam.id}"
                         style="display:none">
                    <span style="display:flex">Preview not available</span>
                </div>
                <div class="camera-card-details" data-camera-id="${cam.id}">${detailsHtml}</div>
            </div>
        </div>
    `}).join('');
    hydratePreviewImages();
    startSmoothImageRefresh();
}

// Maps the stable upload failure classes from the bridge upload worker to
// labels that steer an operator toward the fix.
function uploadClassLabel(cls) {
    switch (cls) {
        case 'host_key_mismatch':
            return 'Host key mismatch (check upload roster)';
        case 'auth_failed':
            return 'Auth failed (check upload credentials)';
        case 'timeout':
            return 'Upload timeout';
        default:
            return 'Upload failure';
    }
}

function buildCameraCardDetails(cam) {
    let captureStatusText = '';
    if (cam.worker_running && status && status.orchestrator) {
        const camStats = status.orchestrator.camera_stats?.find((cs) => cs.camera_id === cam.id);
        if (camStats) {
            if (camStats.capture_stats?.currently_capturing) {
                captureStatusText = '<span class="status-active">🔴 Capturing now</span>';
            } else if (camStats.capture_stats?.next_capture_time) {
                const nextTime = new Date(camStats.capture_stats.next_capture_time);
                const now = new Date();
                const secondsUntil = Math.max(0, Math.floor((nextTime - now) / 1000));
                captureStatusText = `<span class="status-info">Next: ${secondsUntil}s</span>`;
            }
        }
    }
    let uploadStatusText = '';
    if (status?.orchestrator?.upload_stats?.currently_uploading) {
        uploadStatusText = '<span class="status-active">🔴 Uploading</span>';
    }
    let uploadAttemptText = '';
    const attemptAge = timeAgo(cam.worker_last_upload_attempt);
    if (attemptAge) {
        uploadAttemptText = `
            <div class="detail-row">
                <span class="label">Last Upload Attempt</span>
                <span class="value">${attemptAge}</span>
            </div>
        `;
    }
    let uploadFailureText = '';
    if (cam.worker_last_upload_failure_class) {
        // Per-camera upload state from the worker: the class steers the
        // operator, the reason carries the host-specific detail. The age
        // is the timestamped-history framing: the worker keeps
        // last-failure state on purpose, so a recovered pipeline shows
        // when the failure was, not that it is happening now.
        const perCamReason = cam.worker_last_upload_failure_reason || '';
        const perCamFailures = status?.orchestrator?.upload_stats?.per_camera_failures?.[cam.id] || 0;
        const perCamAge = timeAgo(cam.worker_last_upload_failure);
        uploadFailureText = `
            <div class="detail-row error">
                <span class="label">Last Upload Failure</span>
                <span class="value">${escapeHtml(uploadClassLabel(cam.worker_last_upload_failure_class))}${perCamAge ? ' \u00b7 ' + perCamAge : ''}</span>
            </div>
        `;
        if (perCamFailures > 0) {
            uploadFailureText += `
                <div class="detail-row error">
                    <span class="label">Consecutive Failures</span>
                    <span class="value">${perCamFailures}</span>
                </div>
            `;
        }
        if (perCamReason) {
            uploadFailureText += `
                <div class="detail-row error">
                    <span class="label">Last Error</span>
                    <span class="value">${escapeHtml(perCamReason.substring(0, 50))}</span>
                </div>
            `;
        }
    } else if (status?.orchestrator?.upload_stats) {
        const failures = status.orchestrator.upload_stats.per_camera_failures?.[cam.id] || 0;
        const lastReason = status.orchestrator.upload_stats.last_failure_reason;
        if (failures > 0) {
            uploadFailureText = `
                <div class="detail-row error">
                    <span class="label">Upload Failures</span>
                    <span class="value">${failures}</span>
                </div>
            `;
            if (lastReason) {
                uploadFailureText += `
                    <div class="detail-row error">
                        <span class="label">Last Error</span>
                        <span class="value">${escapeHtml(lastReason.substring(0, 50))}</span>
                    </div>
                `;
            }
        }
    }
    let captureErrorText = '';
    if (status?.orchestrator) {
        const camStats = status.orchestrator.camera_stats?.find((cs) => cs.camera_id === cam.id);
        if (camStats?.last_error?.Message) {
            const errorMsg = camStats.last_error.Message;
            let shortError = errorMsg;
            if (errorMsg.includes('Connection refused')) {
                shortError = 'Connection refused - RTSP server not available';
            } else if (errorMsg.includes('timed out')) {
                shortError = 'Connection timed out';
            } else if (errorMsg.includes('Authentication')) {
                shortError = 'Authentication failed';
            } else {
                const lines = errorMsg.split('\n').filter((l) => l.trim());
                shortError = lines[lines.length - 1] || errorMsg.substring(0, 80);
            }
            captureErrorText = `
                <div class="detail-row error">
                    <span class="label">⚠️ Capture Error</span>
                    <span class="value">${escapeHtml(shortError)}</span>
                </div>
            `;
            if (camStats.is_backing_off) {
                captureErrorText += `
                    <div class="detail-row error">
                        <span class="label">Status</span>
                        <span class="value">Backing off, will retry soon</span>
                    </div>
                `;
            }
        }
    }
    let queueCount = 0;
    let queueStatusClass = 'healthy';
    if (status?.orchestrator) {
        const camStats = status.orchestrator.camera_stats?.find((cs) => cs.camera_id === cam.id);
        if (camStats?.queue_stats) {
            queueCount = camStats.queue_stats.image_count || 0;
            const queuePercent = (queueCount / 50) * 100;
            if (queuePercent > 80) queueStatusClass = 'critical';
            else if (queuePercent > 50) queueStatusClass = 'warning';
        }
    }
    return `
        <div class="detail-row">
            <span class="label">Type</span>
            <span class="value">${escapeHtml(cam.type)}</span>
        </div>
        <div class="detail-row">
            <span class="label">Capture Interval</span>
            <span class="value">${cam.capture_interval_seconds}s</span>
        </div>
        <div class="detail-row">
            <span class="label">Status</span>
            <span class="value">${captureStatusText}${uploadStatusText ? ' | ' + uploadStatusText : ''}</span>
        </div>
        <div class="detail-row">
            <span class="label">Upload User</span>
            <span class="value">${escapeHtml(cam.upload?.username || 'Not configured')}</span>
        </div>
        <div class="detail-row">
            <span class="label">Upload Host</span>
            <span class="value">${escapeHtml(cam.upload?.host || 'upload.aviationwx.org')}</span>
        </div>
        ${captureErrorText}
        ${uploadAttemptText}
        ${uploadFailureText}
        <div class="queue-health">
            <div class="queue-health-label">
                <span>Queue</span>
                <span>${queueCount} files</span>
            </div>
            <div class="queue-health-bar">
                <div class="queue-health-fill ${queueStatusClass}" style="width: ${Math.min(100, (queueCount / 50) * 100)}%"></div>
            </div>
        </div>
    `;
}

function updateCameraListStatus() {
    if (!status?.orchestrator) return;
    document.querySelectorAll('.camera-card[data-camera-id]').forEach((card) => {
        const cameraId = card.dataset.cameraId;
        const cam = cameras.find((c) => c.id === cameraId);
        if (!cam) return;
        const detailsEl = card.querySelector('.camera-card-details');
        if (detailsEl) {
            detailsEl.innerHTML = buildCameraCardDetails(cam);
        }
    });
}

// Time management
function populateTimezones() {
    const select = document.getElementById('timezone');
    TIMEZONES.forEach(tz => {
        const option = document.createElement('option');
        option.value = tz.value;
        option.textContent = tz.label;
        select.appendChild(option);
    });
}

function startTimeUpdates() {
    updateTimeDisplay();
    timeUpdateInterval = setInterval(updateTimeDisplay, 1000);
}

let refreshDelayMs = 5000;
let refreshFailures = 0;

function startAutoRefresh() {
    const tick = async () => {
        if (!isAuthenticated()) {
            // Keep the refresh chain alive across sign-out so it resumes on re-login.
            setTimeout(tick, 5000);
            return;
        }
        try {
            if (!(await refreshStatus())) {
                throw new Error('status refresh failed');
            }

            const activeSection = document.querySelector('.section.active');
            if (activeSection && (activeSection.id === 'dashboard' || activeSection.id === 'cameras')) {
                await loadCameras();
            }
            refreshFailures = 0;
            refreshDelayMs = 5000;
        } catch (error) {
            console.error('Auto-refresh error:', error);
            refreshFailures++;
            refreshDelayMs = Math.min(30000, 5000 * (2 ** Math.min(refreshFailures, 3)));
        }
        setTimeout(tick, refreshDelayMs);
    };
    tick();
}

function updateTimeDisplay() {
    const now = new Date();
    const utc = now.toISOString();
    
    // UTC display
    document.getElementById('utcTime').textContent = formatTime(now, 'UTC');
    
    // Local display based on configured timezone
    const tz = document.getElementById('timezone').value || Intl.DateTimeFormat().resolvedOptions().timeZone;
    document.getElementById('localTime').textContent = formatTime(now, tz);
    
    // Header time display
    document.getElementById('timeDisplay').textContent = `UTC ${formatTime(now, 'UTC')}`;
}

// timeAgo renders an elapsed time in the most readable unit ("45s ago",
// "12m ago", "3h ago", "2d ago"). Empty string for an unparseable value.
function timeAgo(isoValue) {
    const then = new Date(isoValue);
    if (isNaN(then)) {
        return '';
    }
    const seconds = Math.max(0, Math.floor((Date.now() - then) / 1000));
    if (seconds < 60) {
        return seconds + 's ago';
    }
    const minutes = Math.floor(seconds / 60);
    if (minutes < 60) {
        return minutes + 'm ago';
    }
    const hours = Math.floor(minutes / 60);
    if (hours < 24) {
        return hours + 'h ago';
    }
    return Math.floor(hours / 24) + 'd ago';
}

function formatTime(date, timezone) {
    try {
        return date.toLocaleTimeString('en-US', {
            timeZone: timezone,
            hour: '2-digit',
            minute: '2-digit',
            second: '2-digit',
            hour12: false
        });
    } catch {
        return '--:--:--';
    }
}

function updateSettingsUnsavedHints() {
    const set = (id, dirty) => {
        const el = document.getElementById(id);
        if (el) el.style.display = dirty ? 'block' : 'none';
    };
    set('timezoneUnsavedHint', timezoneDirty);
    set('webConsoleUnsavedHint', webConsoleDirty);
    set('uploadSettingsUnsavedHint', uploadSettingsDirty);
    set('apiLinkUnsavedHint', apiLinkDirty);
}

function markTimezoneDirty() {
    timezoneDirty = true;
    updateSettingsUnsavedHints();
}

function markWebConsoleDirty() {
    webConsoleDirty = true;
    updateSettingsUnsavedHints();
}

function markUploadSettingsDirty() {
    uploadSettingsDirty = true;
    updateSettingsUnsavedHints();
}

function markAPILinkDirty() {
    apiLinkDirty = true;
    updateSettingsUnsavedHints();
}

async function saveTimezone() {
    const timezone = document.getElementById('timezone').value;
    try {
        await api('/time', {
            method: 'PUT',
            body: JSON.stringify({ timezone }),
        });
    } catch (err) {
        alert('Failed to save timezone: ' + err.message);
        return;
    }
    timezoneDirty = false;
    updateSettingsUnsavedHints();
    await loadConfig();
    updateTimeDisplay();
    showNotification('✅ Timezone updated! Workers reloaded automatically.', 'success');
}

// Notification system
function showNotification(message, type = 'info') {
    const notification = document.createElement('div');
    notification.className = `notification notification-${type}`;
    notification.textContent = message;
    notification.style.cssText = `
        position: fixed;
        top: 80px;
        right: 20px;
        padding: 15px 20px;
        background: ${type === 'success' ? '#28a745' : type === 'warning' ? '#ffc107' : '#007bff'};
        color: white;
        border-radius: 4px;
        box-shadow: 0 2px 8px rgba(0,0,0,0.2);
        z-index: 10000;
        animation: slideIn 0.3s ease-out;
    `;
    document.body.appendChild(notification);
    
    setTimeout(() => {
        notification.style.animation = 'slideOut 0.3s ease-in';
        setTimeout(() => notification.remove(), 300);
    }, 3000);
}

// Camera management
function showAddCamera() {
    showModal('Add Camera', getCameraFormHtml());
}

function editCamera(id) {
    const cam = cameras.find(c => c.id === id);
    if (!cam) return;
    showModal('Edit Camera', getCameraFormHtml(cam));
}

function getCameraFormHtml(cam = null) {
    const isEdit = cam !== null;
    return `
        <form id="cameraForm" onsubmit="saveCamera(event, ${isEdit ? `'${cam.id}'` : 'null'})">
            <div class="form-section">
                <div class="form-section-title">Camera Details</div>
                
                <div class="form-group">
                    <label for="camName">Display Name</label>
                    <input type="text" id="camName" class="form-control" required
                           value="${escapeHtml(cam?.name || '')}"
                           placeholder="e.g., KORD West Camera">
                    <p class="form-help">
                        ${isEdit
        ? `Internal id <code>${escapeHtml(cam.id)}</code> is fixed (queue and paths).`
        : 'A unique camera id is generated from this name (e.g. &quot;KORD West&quot; → <code>kord-west</code>). If the name matches an existing camera, a suffix is added automatically.'}
                    </p>
                </div>
                <input type="hidden" id="camExistingId" value="${isEdit ? escapeHtml(cam.id) : ''}">
                
                <div class="form-group">
                    <label for="camType">Camera Type</label>
                    <select id="camType" class="form-control" required onchange="updateCameraTypeFields()">
                        <option value="">-- Select Type --</option>
                        <option value="http" ${cam?.type === 'http' ? 'selected' : ''}>HTTP Snapshot</option>
                        <option value="rtsp" ${cam?.type === 'rtsp' ? 'selected' : ''}>RTSP Stream</option>
                        <option value="onvif" ${cam?.type === 'onvif' ? 'selected' : ''}>ONVIF Camera</option>
                    </select>
                </div>
                
                <div id="httpFields" style="display: ${cam?.type === 'http' ? 'block' : 'none'}">
                    <div class="form-group">
                        <label for="camSnapshotUrl">Snapshot URL</label>
                        <input type="url" id="camSnapshotUrl" class="form-control" 
                               value="${escapeHtml(cam?.snapshot_url || '')}"
                               placeholder="http://192.168.1.100/snapshot.jpg">
                    </div>
                    <div class="form-row">
                        <div class="form-group">
                            <label for="camAuthUser">Camera Username</label>
                            <input type="text" id="camAuthUser" class="form-control" 
                                   value="${escapeHtml(cam?.auth?.username || '')}"
                                   placeholder="admin">
                        </div>
                        <div class="form-group">
                            <label for="camAuthPass">Camera Password</label>
                            <input type="password" id="camAuthPass" class="form-control" 
                                   placeholder="••••••••">
                        </div>
                    </div>
                </div>
                
                <div id="rtspFields" style="display: ${cam?.type === 'rtsp' ? 'block' : 'none'}">
                    <div class="form-group">
                        <label for="camRtspUrl">RTSP URL</label>
                        <input type="text" id="camRtspUrl" class="form-control" 
                               value="${escapeHtml(cam?.rtsp?.url || '')}"
                               placeholder="rtsp://192.168.1.100:554/stream">
                    </div>
                    <div class="form-row">
                        <div class="form-group">
                            <label for="camRtspUser">RTSP Username</label>
                            <input type="text" id="camRtspUser" class="form-control" 
                                   value="${escapeHtml(cam?.rtsp?.username || '')}"
                                   placeholder="admin">
                        </div>
                        <div class="form-group">
                            <label for="camRtspPass">RTSP Password</label>
                            <input type="password" id="camRtspPass" class="form-control" 
                                   placeholder="••••••••">
                        </div>
                    </div>
                </div>
                
                <div id="onvifFields" style="display: ${cam?.type === 'onvif' ? 'block' : 'none'}">
                    <div class="form-group">
                        <label for="camOnvifEndpoint">ONVIF Endpoint</label>
                        <input type="text" id="camOnvifEndpoint" class="form-control" 
                               value="${escapeHtml(cam?.onvif?.endpoint || '')}"
                               placeholder="http://192.168.1.100/onvif/device_service">
                        <small>Full ONVIF device service URL</small>
                    </div>
                    <div class="form-row">
                        <div class="form-group">
                            <label for="camOnvifUser">ONVIF Username</label>
                            <input type="text" id="camOnvifUser" class="form-control" 
                                   value="${escapeHtml(cam?.onvif?.username || '')}"
                                   placeholder="admin">
                        </div>
                        <div class="form-group">
                            <label for="camOnvifPass">ONVIF Password</label>
                            <input type="password" id="camOnvifPass" class="form-control" 
                                   placeholder="••••••••">
                        </div>
                    </div>
                    <div class="form-group">
                        <label for="camOnvifProfile">Profile Token (optional)</label>
                        <input type="text" id="camOnvifProfile" class="form-control" 
                               value="${escapeHtml(cam?.onvif?.profile_token || '')}"
                               placeholder="profile_1">
                        <small>Leave empty to use default profile</small>
                    </div>
                </div>
                
                <div class="form-group">
                    <label for="camInterval">Capture Interval (seconds)</label>
                    <input type="number" id="camInterval" class="form-control" 
                           value="${cam?.capture_interval_seconds || 60}"
                           min="1" max="1800" required>
                    <p class="form-help">How often to capture images (1 second to 30 minutes)</p>
                </div>
                
                <button type="button" class="btn" onclick="testCamera()">Test Snapshot</button>
                <div id="cameraTestResult" class="camera-test-result"></div>
            </div>
            
            <div class="form-section">
                <div class="form-section-title">Image Quality & Bandwidth</div>
                <p class="form-help" style="margin-bottom: var(--space-md)">
                    Control image resolution and quality to manage bandwidth usage.
                </p>
                
                <div class="form-group">
                    <label for="imagePreset">Quality Preset</label>
                    <select id="imagePreset" class="form-control" onchange="updateImagePreset()">
                        <option value="original" ${!cam?.image?.max_width ? 'selected' : ''}>Original (no processing)</option>
                        <option value="high" ${cam?.image?.max_width === 1920 ? 'selected' : ''}>High (1080p, quality 90)</option>
                        <option value="medium" ${cam?.image?.max_width === 1280 ? 'selected' : ''}>Medium (720p, quality 80)</option>
                        <option value="low" ${cam?.image?.max_width === 640 ? 'selected' : ''}>Low (480p, quality 70)</option>
                        <option value="custom">Custom</option>
                    </select>
                </div>
                
                <div id="customImageSettings" style="display: none;">
                    <div class="form-row">
                        <div class="form-group">
                            <label for="imageMaxWidth">Max Width (px)</label>
                            <input type="number" id="imageMaxWidth" class="form-control" 
                                   value="${cam?.image?.max_width || ''}"
                                   min="0" max="4096" placeholder="0 = original">
                        </div>
                        <div class="form-group">
                            <label for="imageMaxHeight">Max Height (px)</label>
                            <input type="number" id="imageMaxHeight" class="form-control" 
                                   value="${cam?.image?.max_height || ''}"
                                   min="0" max="4096" placeholder="0 = original">
                        </div>
                    </div>
                    <div class="form-group">
                        <label for="imageQuality">JPEG Quality (1-100)</label>
                        <input type="range" id="imageQuality" class="form-control" 
                               value="${cam?.image?.quality || 85}"
                               min="1" max="100" oninput="document.getElementById('qualityValue').textContent = this.value">
                        <div style="display: flex; justify-content: space-between; font-size: 0.8rem; color: var(--color-text-muted);">
                            <span>Smaller files</span>
                            <span id="qualityValue">${cam?.image?.quality || 85}</span>
                            <span>Better quality</span>
                        </div>
                    </div>
                </div>
            </div>
            
            <div class="form-section">
                <div class="form-section-title">SFTP upload (this camera)</div>
                <p class="form-help" style="margin-bottom: var(--space-md)">
                    Request a dedicated SFTP account for this camera from <a href="mailto:contact@aviationwx.org">contact@aviationwx.org</a>.
                    Do not reuse the same host, username, and port for another camera — each camera must have its own credentials.
                </p>
                
                <div class="form-row">
                    <div class="form-group">
                        <label for="uploadUser">SFTP username (this camera)</label>
                        <input type="text" id="uploadUser" class="form-control" 
                               value="${escapeHtml(cam?.upload?.username || '')}"
                               required placeholder="e.g. account assigned to this camera">
                    </div>
                    <div class="form-group">
                        <label for="uploadPass">SFTP password (this camera)</label>
                        <div class="password-input-row">
                            <input type="password" id="uploadPass" class="form-control" spellcheck="false"
                                   ${isEdit ? 'autocomplete="current-password" placeholder="Leave blank to keep current password"' : 'autocomplete="new-password" required placeholder="Password for this camera account"'}
                            >
                            <button type="button" class="btn btn-secondary btn-sm" id="uploadPassToggle" aria-pressed="false" aria-label="Show SFTP password" onclick="togglePasswordField('uploadPass', 'uploadPassToggle', 'SFTP password')">Show</button>
                        </div>
                    </div>
                </div>
                
                <div class="form-group">
                    <label for="uploadHost">Upload Server</label>
                    <input type="text" id="uploadHost" class="form-control" 
                           value="${escapeHtml(cam?.upload?.host || 'upload.aviationwx.org')}"
                           readonly>
                    <p class="form-help">Default server for aviationwx.org</p>
                </div>
                
                <div class="form-group">
                    <label for="uploadPort">Upload Server Port</label>
                    <input type="number" id="uploadPort" class="form-control" 
                           value="${cam?.upload?.port || 2222}"
                           min="1" max="65535" required>
                    <p class="form-help">SFTP port (default: 2222)</p>
                </div>
                
                <div class="form-group">
                    <label for="uploadBasePath">Upload Directory</label>
                    <input type="text" id="uploadBasePath" class="form-control" 
                           value="${escapeHtml(cam?.upload?.base_path || '/files')}"
                           placeholder="/files">
                    <p class="form-help">SFTP base directory for uploads (default: /files)</p>
                </div>
                
                <button type="button" class="btn" onclick="testUpload()">Test Connection</button>
                <div id="uploadTestResult"></div>
            </div>
            
            <div class="form-group">
                <label>
                    <input type="checkbox" id="camEnabled" ${cam?.enabled !== false ? 'checked' : ''}>
                    Enable camera
                </label>
            </div>
            
            <div style="display: flex; gap: var(--space-md); justify-content: flex-end; margin-top: var(--space-lg);">
                <button type="button" class="btn" onclick="closeModal()">Cancel</button>
                <button type="submit" class="btn btn-primary">${isEdit ? 'Save Changes' : 'Add Camera'}</button>
            </div>
        </form>
    `;
}

function updateCameraTypeFields() {
    const type = document.getElementById('camType').value;
    document.getElementById('httpFields').style.display = type === 'http' ? 'block' : 'none';
    document.getElementById('rtspFields').style.display = type === 'rtsp' ? 'block' : 'none';
    document.getElementById('onvifFields').style.display = type === 'onvif' ? 'block' : 'none';
}

function updateImagePreset() {
    const preset = document.getElementById('imagePreset').value;
    const customDiv = document.getElementById('customImageSettings');
    
    if (preset === 'custom') {
        customDiv.style.display = 'block';
        return;
    }
    
    customDiv.style.display = 'none';
    
    // Apply preset values (these get read by saveCamera)
    const presets = {
        original: { maxWidth: 0, maxHeight: 0, quality: 0 },
        high: { maxWidth: 1920, maxHeight: 1080, quality: 90 },
        medium: { maxWidth: 1280, maxHeight: 720, quality: 80 },
        low: { maxWidth: 640, maxHeight: 480, quality: 70 },
    };
    
    const p = presets[preset];
    if (p) {
        document.getElementById('imageMaxWidth').value = p.maxWidth || '';
        document.getElementById('imageMaxHeight').value = p.maxHeight || '';
        document.getElementById('imageQuality').value = p.quality || 85;
        document.getElementById('qualityValue').textContent = p.quality || 85;
    }
}

async function saveCamera(event, existingId = null) {
    event.preventDefault();

    const uploadHost = document.getElementById('uploadHost').value || 'upload.aviationwx.org';
    const uploadPort = parseInt(document.getElementById('uploadPort').value, 10) || 2222;
    const uploadUser = document.getElementById('uploadUser').value;
    if (typeof window.findConflictingCameraId === 'function') {
        const conflictId = window.findConflictingCameraId(cameras, existingId, uploadHost, uploadPort, uploadUser);
        if (conflictId) {
            alert(`This SFTP account (host, port, and username) is already used by camera "${conflictId}". Each camera must have its own SFTP credentials from aviationwx.org.`);
            return;
        }
    }
    
    const displayName = document.getElementById('camName').value.trim();
    if (!displayName) {
        alert('Please enter a display name.');
        return;
    }

    const type = document.getElementById('camType').value;
    const basePath = document.getElementById('uploadBasePath')?.value || '/files';
    const camera = {
        name: displayName,
        type: type,
        enabled: document.getElementById('camEnabled').checked,
        capture_interval_seconds: parseInt(document.getElementById('camInterval').value, 10),
        upload: {
            protocol: 'sftp',
            host: uploadHost,
            port: uploadPort,
            username: document.getElementById('uploadUser').value,
            password: document.getElementById('uploadPass').value || undefined,
            base_path: basePath,
        }
    };
    if (existingId) {
        camera.id = existingId;
    }
    
    // Image processing settings
    const maxWidth = parseInt(document.getElementById('imageMaxWidth').value, 10) || 0;
    const maxHeight = parseInt(document.getElementById('imageMaxHeight').value, 10) || 0;
    const quality = parseInt(document.getElementById('imageQuality').value, 10) || 0;
    
    if (maxWidth > 0 || maxHeight > 0 || (quality > 0 && quality !== 85)) {
        camera.image = {
            max_width: maxWidth,
            max_height: maxHeight,
            quality: quality,
        };
    }
    
    if (type === 'http') {
        camera.snapshot_url = document.getElementById('camSnapshotUrl').value;
        const authUser = document.getElementById('camAuthUser').value;
        const authPass = document.getElementById('camAuthPass').value;
        if (authUser) {
            camera.auth = {
                type: 'basic',
                username: authUser,
                password: authPass,
            };
        }
    } else if (type === 'rtsp') {
        camera.rtsp = {
            url: document.getElementById('camRtspUrl').value,
            username: document.getElementById('camRtspUser').value,
            password: document.getElementById('camRtspPass').value,
        };
    } else if (type === 'onvif') {
        camera.onvif = {
            endpoint: document.getElementById('camOnvifEndpoint').value,
            username: document.getElementById('camOnvifUser').value,
            password: document.getElementById('camOnvifPass').value,
            profile_token: document.getElementById('camOnvifProfile').value || undefined,
        };
    }
    
    try {
        if (existingId) {
            await api(`/cameras/${existingId}`, {
                method: 'PUT',
                body: JSON.stringify(camera),
            });
        } else {
            await api('/cameras', {
                method: 'POST',
                body: JSON.stringify(camera),
            });
        }

        cameraFormDirty = false;
        closeModal();
        await loadCameras();
    } catch (err) {
        alert('Failed to save camera: ' + err.message);
    }
}

async function deleteCamera(id) {
    if (!confirm(`Are you sure you want to delete this camera?`)) {
        return;
    }
    
    try {
        await api(`/cameras/${id}`, { method: 'DELETE' });
        await loadCameras();
    } catch (err) {
        alert('Failed to delete camera: ' + err.message);
    }
}

let lastCameraPreviewUrl = null;

async function testCamera() {
    const resultDiv = document.getElementById('cameraTestResult');
    if (lastCameraPreviewUrl) {
        URL.revokeObjectURL(lastCameraPreviewUrl);
        lastCameraPreviewUrl = null;
    }
    resultDiv.innerHTML = '<div class="test-result" style="background: var(--color-bg)">Testing snapshot...</div>';
    resultDiv.className = 'camera-test-result';

    const camera = buildCameraConfigFromForm();
    if (!camera) {
        resultDiv.innerHTML = '<div class="test-result error">✗ Please fill in camera type and required fields</div>';
        return;
    }

    try {
        const response = await fetchWithAuth('/api/test/camera', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(camera),
        });

        if (response.ok) {
            const blob = await response.blob();
            const url = URL.createObjectURL(blob);
            lastCameraPreviewUrl = url;
            resultDiv.innerHTML = `
                <div class="test-result success">✓ Snapshot successful!</div>
                <div class="camera-preview">
                    <img src="${url}" alt="Camera preview">
                </div>
            `;
        } else {
            const errorText = await response.text();
            const msg = errorText.replace(/^Test failed: /, '').trim();
            resultDiv.innerHTML = `<div class="test-result error">✗ ${escapeHtml(msg || 'Snapshot failed')}</div>`;
        }
    } catch (err) {
        resultDiv.innerHTML = `<div class="test-result error">✗ ${escapeHtml(err.message)}</div>`;
    }
}

function buildCameraConfigFromForm() {
    const type = document.getElementById('camType')?.value;
    if (!type) return null;

    const name = document.getElementById('camName')?.value?.trim();
    const existing = document.getElementById('camExistingId')?.value?.trim();
    let provisionalId = existing;
    if (!provisionalId && typeof window.slugCameraIdFromName === 'function') {
        provisionalId = window.slugCameraIdFromName(name);
    }
    const values = {
        type,
        id: provisionalId || undefined,
        snapshot_url: document.getElementById('camSnapshotUrl')?.value,
        auth_user: document.getElementById('camAuthUser')?.value,
        auth_pass: document.getElementById('camAuthPass')?.value,
        rtsp_url: document.getElementById('camRtspUrl')?.value,
        rtsp_user: document.getElementById('camRtspUser')?.value,
        rtsp_pass: document.getElementById('camRtspPass')?.value,
        onvif_endpoint: document.getElementById('camOnvifEndpoint')?.value,
        onvif_user: document.getElementById('camOnvifUser')?.value,
        onvif_pass: document.getElementById('camOnvifPass')?.value,
        onvif_profile: document.getElementById('camOnvifProfile')?.value,
    };
    return window.buildCameraConfigFromFormValues(values);
}

async function testUpload() {
    const resultDiv = document.getElementById('uploadTestResult');
    resultDiv.innerHTML = '<div class="test-result" style="background: var(--color-bg)">Testing connection...</div>';

    try {
        const result = await api('/test/upload', {
            method: 'POST',
            body: JSON.stringify({
                protocol: 'sftp',
                host: document.getElementById('uploadHost').value || 'upload.aviationwx.org',
                port: parseInt(document.getElementById('uploadPort').value) || 2222,
                username: document.getElementById('uploadUser').value,
                password: document.getElementById('uploadPass').value,
                base_path: document.getElementById('uploadBasePath')?.value || '/files',
            }),
        });

        if (result.status === 'ok') {
            resultDiv.innerHTML = '<div class="test-result success">✓ SFTP connection successful!</div>';
        } else {
            resultDiv.innerHTML = `<div class="test-result error">✗ ${escapeHtml(result.error || 'Connection failed')}</div>`;
        }
    } catch (err) {
        resultDiv.innerHTML = `<div class="test-result error">✗ ${escapeHtml(err.message)}</div>`;
    }
}

// Settings
async function saveWebSettings() {
    // Keep the entered bytes as the password so it matches what the operator signs
    // in with (the login form does not trim); reject an empty trimmed value.
    const password = document.getElementById('webPassword').value;
    if (!password.trim()) {
        alert('Please enter a password');
        return;
    }

    if (!config) {
        await loadConfig();
    }
    if (!config) {
        alert('Unable to load settings. Refresh the page and try again.');
        return;
    }

    try {
        // Handler replaces web_console wholesale; merge with GET snapshot so listen port is not cleared.
        await api('/config', {
            method: 'PUT',
            body: JSON.stringify({ web_console: buildWebConsolePayload(password) }),
        });
        document.getElementById('webPassword').value = '';
        webConsoleDirty = false;
        updateSettingsUnsavedHints();
        showNotification('✅ Password updated successfully.', 'success');
        await loadConfig();
    } catch (err) {
        alert('Failed to save: ' + err.message);
    }
}

// Global Settings (concurrent uploads, update channel, timeouts)
async function loadGlobalSettings() {
    if (!config) return;
    if (timezoneDirty || webConsoleDirty || uploadSettingsDirty) {
        updateSettingsUnsavedHints();
        return;
    }

    // Load max concurrent uploads (from top-level, not nested in global)
    const maxConcurrent = config.max_concurrent_uploads || 2;
    const maxConcurrentSelect = document.getElementById('maxConcurrentUploads');
    if (maxConcurrentSelect) {
        maxConcurrentSelect.value = maxConcurrent.toString();
    }

    const maxCapturesSelect = document.getElementById('maxConcurrentCaptures');
    if (maxCapturesSelect) {
        if (config.max_concurrent_captures_auto === true) {
            maxCapturesSelect.value = '0';
        } else {
            const n = config.max_concurrent_captures;
            const maxCaptures = (typeof n === 'number' && n >= 1 && n <= 10) ? n : 2;
            maxCapturesSelect.value = maxCaptures.toString();
        }
    }
    
    // Load update channel
    const updateChannel = config.update_channel || 'latest';
    const updateChannelSelect = document.getElementById('updateChannel');
    if (updateChannelSelect) {
        updateChannelSelect.value = updateChannel;
    }
    
    // Load timeout settings
    const timeoutConnect = config.timeout_connect_seconds || 60;
    const timeoutConnectInput = document.getElementById('timeoutConnect');
    if (timeoutConnectInput) {
        timeoutConnectInput.value = timeoutConnect;
    }
    
    const timeoutUpload = config.timeout_upload_seconds || 300;
    const timeoutUploadInput = document.getElementById('timeoutUpload');
    if (timeoutUploadInput) {
        timeoutUploadInput.value = timeoutUpload;
    }

    updateSettingsUnsavedHints();
}

function loadAPILinkSettings() {
    if (!config) return;
    if (apiLinkDirty) {
        updateSettingsUnsavedHints();
        return;
    }
    const api = config.api || {};
    const enabledEl = document.getElementById('apiEnabled');
    const keyEl = document.getElementById('apiKey');
    const baseEl = document.getElementById('apiBaseUrl');
    const hintEl = document.getElementById('apiKeyHint');
    if (enabledEl) enabledEl.checked = Boolean(api.enabled);
    if (keyEl) {
        keyEl.value = '';
        keyEl.placeholder = api.key_set
            ? `Current: ${api.key_hint || 'awxb_...'} (leave blank to keep)`
            : 'Paste awxb_... key';
    }
    if (baseEl) {
        baseEl.value = api.base_url || '';
    }
    if (hintEl) {
        hintEl.textContent = api.key_set
            ? `Current key: ${api.key_hint}. Leave blank when saving to keep it.`
            : 'Paste a key from aviationwx.org. Leave blank when saving to keep the current key.';
    }
    if (api.base_url && api.base_url !== 'https://api.aviationwx.org') {
        const details = document.getElementById('apiAdvancedDetails');
        if (details) details.open = true;
    }
    updateSettingsUnsavedHints();
}

function updateAPILinkStatusPanel(apiLink) {
    const panel = document.getElementById('apiLinkStatusPanel');
    if (!panel) return;
    if (!apiLink) {
        panel.innerHTML = '<p class="form-help">Enable the link and save an API key to connect.</p>';
        return;
    }
    const connected = Boolean(apiLink.configured) && String(apiLink.status || '').toLowerCase() === 'operational';
    const statusLabel = connected ? 'Connected' : (apiLink.status || 'Not connected');
    const rows = [];
    rows.push(`<div class="info-row"><span>Status</span><code>${escapeHtml(statusLabel)}</code></div>`);
    if (apiLink.airport_id) {
        const airport = apiLink.airport_name
            ? `${apiLink.airport_id} - ${apiLink.airport_name}`
            : String(apiLink.airport_id);
        rows.push(`<div class="info-row"><span>Airport</span><code>${escapeHtml(airport)}</code></div>`);
    }
    if (apiLink.last_health_ok) {
        rows.push(`<div class="info-row"><span>Last successful check</span><code>${escapeHtml(String(apiLink.last_health_ok))}</code></div>`);
    }
    if (apiLink.last_error) {
        rows.push(`<div class="info-row"><span>Last error</span><code>${escapeHtml(String(apiLink.last_error))}</code></div>`);
    }
    panel.innerHTML = rows.join('');
}

async function saveAPILinkSettings() {
    const enabled = document.getElementById('apiEnabled')?.checked === true;
    const key = document.getElementById('apiKey')?.value?.trim() || '';
    const baseUrl = document.getElementById('apiBaseUrl')?.value?.trim() || '';
    if (enabled && key && key.length > 0) {
        // Client-side shape check mirrors core (awxb_ + 48 alnum)
        if (!/^awxb_[A-Za-z0-9]{48}$/.test(key)) {
            alert('API key must be awxb_ followed by exactly 48 letters or digits.');
            return;
        }
    }
    if (enabled && !key && !(config && config.api && config.api.key_set)) {
        alert('Paste an API key before enabling the link, or disable the link.');
        return;
    }
    try {
        const body = {
            api: {
                enabled,
                base_url: baseUrl,
            },
        };
        if (key) {
            body.api.key = key;
        }
        await api('/config', {
            method: 'PUT',
            body: JSON.stringify(body),
        });
        apiLinkDirty = false;
        document.getElementById('apiKey').value = '';
        showNotification('AviationWX link settings saved.', 'success');
        await loadConfig();
        loadAPILinkSettings();
    } catch (err) {
        alert('Failed to save API link: ' + err.message);
    }
}

async function testAPIBootstrap() {
    const resultDiv = document.getElementById('apiLinkTestResult');
    if (resultDiv) resultDiv.innerHTML = '<div class="test-result">Testing connection...</div>';
    const key = document.getElementById('apiKey')?.value?.trim() || '';
    const baseUrl = document.getElementById('apiBaseUrl')?.value?.trim() || '';
    try {
        const result = await api('/test/api-bootstrap', {
            method: 'POST',
            body: JSON.stringify({ key, base_url: baseUrl }),
        });
        if (result.status === 'ok' && result.bootstrap) {
            const b = result.bootstrap;
            if (resultDiv) {
                resultDiv.innerHTML = `<div class="test-result success">Connected: ${escapeHtml(b.airport_id || '?')}${b.airport_name ? ' (' + escapeHtml(b.airport_name) + ')' : ''}</div>`;
            }
        } else {
            if (resultDiv) {
                resultDiv.innerHTML = `<div class="test-result error">${escapeHtml(result.error || 'Connection failed')}</div>`;
            }
        }
    } catch (err) {
        if (resultDiv) {
            resultDiv.innerHTML = `<div class="test-result error">${escapeHtml(err.message || String(err))}</div>`;
        }
    }
}

async function testAPIHealth() {
    const resultDiv = document.getElementById('apiLinkTestResult');
    if (resultDiv) resultDiv.innerHTML = '<div class="test-result">Testing link...</div>';
    try {
        const result = await api('/test/api-health', {
            method: 'POST',
            body: JSON.stringify({}),
        });
        if (result.status === 'ok' && result.result) {
            const r = result.result;
            const st = escapeHtml(r.link_status || 'operational');
            const airport = escapeHtml(r.airport_id || '?');
            if (resultDiv) {
                resultDiv.innerHTML = `<div class="test-result success">Health check OK: ${airport} (${st})</div>`;
            }
        } else {
            if (resultDiv) {
                resultDiv.innerHTML = `<div class="test-result error">${escapeHtml(result.error || 'Link test failed')}</div>`;
            }
        }
    } catch (err) {
        if (resultDiv) {
            resultDiv.innerHTML = `<div class="test-result error">${escapeHtml(err.message || String(err))}</div>`;
        }
    }
}

function uploadSshStatusLabel(status) {
    switch (status) {
        case 'ok':
            return 'OK';
        case 'mismatch':
            return 'Mismatch';
        case 'mismatch_pending_heal':
            return 'Mismatch (trusted roster)';
        case 'roster_not_synced':
            return 'Roster not synced';
        case 'roster_sync_failed':
            return 'Roster sync failed';
        case 'probe_failed':
            return 'Probe failed';
        case 'pinned_key_error':
            return 'Pinned key unreadable';
        default:
            return status || 'Unknown';
    }
}

function uploadSshStatusClass(status) {
    switch (status) {
        case 'ok':
            return 'status-ok';
        case 'mismatch':
        case 'mismatch_pending_heal':
            return 'status-warn';
        case 'roster_not_synced':
        case 'roster_sync_failed':
        case 'probe_failed':
        case 'pinned_key_error':
            return 'status-error';
        default:
            return '';
    }
}

function formatTrustedUpdatedAt(value) {
    if (!value) return '—';
    try {
        return new Date(value).toLocaleString();
    } catch (_) {
        return value;
    }
}

function renderUploadSshKeys(endpoints) {
    const panel = document.getElementById('uploadSshKeysPanel');
    if (!panel) return;
    if (!endpoints || endpoints.length === 0) {
        panel.innerHTML = '<p class="form-help">No upload targets configured.</p>';
        return;
    }

    panel.innerHTML = endpoints.map((ep) => {
        const target = escapeHtml(`${ep.host}:${ep.port}`);
        const statusClass = uploadSshStatusClass(ep.status);
        const statusLabel = escapeHtml(uploadSshStatusLabel(ep.status));
        const serverKey = ep.server_key_sha256
            ? escapeHtml(ep.server_key_sha256)
            : (ep.server_key_error ? escapeHtml(`Error: ${ep.server_key_error}`) : '—');
        const pinnedKey = ep.pinned_key_sha256
            ? escapeHtml(ep.pinned_key_sha256)
            : (ep.pinned_key_error ? escapeHtml(`Error: ${ep.pinned_key_error}`) : '—');
        const roster = (ep.trusted_roster_sha256 && ep.trusted_roster_sha256.length)
            ? escapeHtml(ep.trusted_roster_sha256.join(', '))
            : '—';
        const source = ep.trusted_source
            ? escapeHtml(`${ep.trusted_source} (${formatTrustedUpdatedAt(ep.trusted_updated_at)})`)
            : '—';
        const rosterURL = ep.https_roster_url ? escapeHtml(ep.https_roster_url) : '—';
        const rosterSyncError = ep.roster_sync_error
            ? `<div class="info-row">
                    <span>Roster sync</span>
                    <span style="color:var(--color-danger);">${escapeHtml(ep.roster_sync_error)}</span>
                </div>`
            : '';
        return `
            <div class="upload-ssh-endpoint">
                <div class="info-row">
                    <span>Target</span>
                    <code>${target}</code>
                </div>
                <div class="info-row">
                    <span>Status</span>
                    <span class="upload-ssh-status ${statusClass}">${statusLabel}</span>
                </div>
                <div class="info-row">
                    <span>Server key (live)</span>
                    <code>${serverKey}</code>
                </div>
                <div class="info-row">
                    <span>Pinned key</span>
                    <code>${pinnedKey}</code>
                </div>
                <div class="info-row">
                    <span>Trusted roster</span>
                    <code>${roster}</code>
                </div>
                <div class="info-row">
                    <span>Roster source</span>
                    <span>${source}</span>
                </div>
                <div class="info-row">
                    <span>HTTPS roster URL</span>
                    <code>${rosterURL}</code>
                </div>
                ${rosterSyncError}
            </div>
        `;
    }).join('');
}

async function loadUploadSshKeys() {
    const panel = document.getElementById('uploadSshKeysPanel');
    if (!panel) return;
    panel.innerHTML = '<p class="form-help">Loading SSH host key status…</p>';
    try {
        const data = await api('/upload/ssh-host-keys');
        renderUploadSshKeys(data.endpoints || []);
    } catch (err) {
        console.error('Failed to load SSH host keys:', err);
        panel.innerHTML = `<p class="form-help" style="color:var(--color-danger);">Could not load SSH host key status: ${escapeHtml(err.message)}</p>`;
    }
}

async function refreshUploadSshKeys() {
    const panel = document.getElementById('uploadSshKeysPanel');
    if (!panel) return;
    panel.innerHTML = '<p class="form-help">Refreshing SSH host keys…</p>';
    try {
        const data = await api('/upload/ssh-host-keys', { method: 'POST' });
        renderUploadSshKeys(data.endpoints || []);
    } catch (err) {
        console.error('Failed to refresh SSH host keys:', err);
        panel.innerHTML = `<p class="form-help" style="color:var(--color-danger);">Could not refresh SSH host keys: ${escapeHtml(err.message)}</p>`;
    }
}

async function saveGlobalSettings() {
    const maxConcurrent = parseInt(document.getElementById('maxConcurrentUploads').value);
    const updateChannel = document.getElementById('updateChannel').value;
    const timeoutConnect = parseInt(document.getElementById('timeoutConnect').value);
    const timeoutUpload = parseInt(document.getElementById('timeoutUpload').value);
    
    if (maxConcurrent < 1 || maxConcurrent > 10) {
        alert('Concurrent uploads must be between 1 and 10');
        return;
    }

    const maxCapturesRaw = document.getElementById('maxConcurrentCaptures').value;
    const maxCaptures = maxCapturesRaw === '0' ? 0 : parseInt(maxCapturesRaw, 10);
    if (maxCaptures !== 0 && (maxCaptures < 1 || maxCaptures > 10 || Number.isNaN(maxCaptures))) {
        alert('Concurrent captures must be Auto (profiled) or between 1 and 10');
        return;
    }
    
    if (timeoutConnect < 10 || timeoutConnect > 300) {
        alert('Connection timeout must be between 10 and 300 seconds');
        return;
    }
    
    if (timeoutUpload < 60 || timeoutUpload > 600) {
        alert('Upload timeout must be between 60 and 600 seconds');
        return;
    }
    
    try {
        // Omit nested globals from the body: the server replaces several structs wholesale if present.
        await api('/config', {
            method: 'PUT',
            body: JSON.stringify({
                update_channel: updateChannel,
                max_concurrent_uploads: maxConcurrent,
                max_concurrent_captures: maxCaptures,
                timeout_connect_seconds: timeoutConnect,
                timeout_upload_seconds: timeoutUpload,
            }),
        });

        uploadSettingsDirty = false;
        updateSettingsUnsavedHints();

        showNotification(
            '✅ Settings saved. Upload/capture limits, SFTP timeouts, and update channel apply immediately. Restart the bridge only if you changed the web console listen port.',
            'success'
        );
        
        // Reload config to reflect changes
        await loadConfig();
    } catch (err) {
        alert('Failed to save settings: ' + err.message);
    }
}

// Setup Wizard + incomplete-config banners
const SETUP_DISMISSED_KEY = 'aviationwx_setup_dismissed';
const CONFIG_FAILURE_DISMISSED_KEY = 'aviationwx_config_failure_dismissed';
let wizardStep = 'timezone';

function setupDismissed() {
    try {
        return sessionStorage.getItem(SETUP_DISMISSED_KEY) === '1';
    } catch {
        return false;
    }
}

function setSetupDismissed(v) {
    try {
        if (v) {
            sessionStorage.setItem(SETUP_DISMISSED_KEY, '1');
        } else {
            sessionStorage.removeItem(SETUP_DISMISSED_KEY);
        }
    } catch {
        // ignore
    }
}

function updateSetupBanner() {
    const el = document.getElementById('setupBanner');
    if (!el) return;
    const firstRun = window.isFirstRunSetup ? window.isFirstRunSetup(status) : Boolean(status?.first_run);
    el.style.display = firstRun && !setupDismissed() ? 'block' : 'none';
}

function dismissSetupBanner() {
    setSetupDismissed(true);
    updateSetupBanner();
}

function configFailureDismissed() {
    try {
        return sessionStorage.getItem(CONFIG_FAILURE_DISMISSED_KEY) === '1';
    } catch {
        return false;
    }
}

function setConfigFailureDismissed(v) {
    try {
        if (v) {
            sessionStorage.setItem(CONFIG_FAILURE_DISMISSED_KEY, '1');
        } else {
            sessionStorage.removeItem(CONFIG_FAILURE_DISMISSED_KEY);
        }
    } catch {
        // ignore
    }
}

function dismissConfigFailureBanner() {
    setConfigFailureDismissed(true);
    renderConfigBanners();
}

function renderConfigBanners() {
    const host = document.getElementById('configBanners');
    if (!host) return;
    const parts = [];
    // A failed /api/config load is an operational error, not an incomplete-config
    // state, so it renders ahead of the setup banners and never routes through
    // selectConfigBanners. It also renders when that selector is unavailable.
    const failure = window.configLoadFailureBanner
        ? window.configLoadFailureBanner({ configLoadFailed, dismissed: configFailureDismissed() })
        : null;
    if (failure) {
        parts.push(`<div class="banner banner-error" data-banner-id="${escapeHtml(failure.id)}">
            <div class="banner-content">
                <h3>${escapeHtml(failure.title)}</h3>
                <p>${escapeHtml(failure.body)}</p>
                <button type="button" class="btn btn-secondary" onclick="dismissConfigFailureBanner()">Dismiss</button>
            </div>
        </div>`);
    }
    const select = window.selectConfigBanners;
    if (typeof select === 'function') {
        const banners = select({ config, status, cameras, stations }) || [];
        for (const b of banners) {
            const tone = b.tone === 'strong' ? 'banner-strong' : (b.tone === 'soft' ? 'banner-soft' : 'banner-info');
            parts.push(`<div class="banner ${tone}" data-banner-id="${escapeHtml(b.id)}">
                <div class="banner-content">
                    <h3>${escapeHtml(b.title)}</h3>
                    <p>${escapeHtml(b.body)}</p>
                </div>
            </div>`);
        }
    }
    host.innerHTML = parts.join('');
}

function wizardFooter(primaryLabel, primaryFn, { showSkip = false, skipFn = null, showBack = false, backFn = null } = {}) {
    const back = showBack
        ? `<button type="button" class="btn" onclick="${backFn}">Back</button>`
        : `<button type="button" class="btn" onclick="closeModal()">Cancel</button>`;
    const skip = showSkip
        ? `<button type="button" class="btn" onclick="${skipFn}">Skip</button>`
        : '';
    return `<div style="display:flex;gap:var(--space-md);justify-content:flex-end;margin-top:var(--space-lg);flex-wrap:wrap;">
        ${back}
        ${skip}
        <button type="button" class="btn btn-primary" onclick="${primaryFn}">${primaryLabel}</button>
    </div>`;
}

function wizardGoTimezone() {
    wizardStep = 'timezone';
    renderWizardStep();
}

function wizardGoAPI() {
    wizardStep = 'api';
    renderWizardStep();
}

function wizardGoCameras() {
    wizardStep = 'cameras';
    renderWizardStep();
}

function showSetupWizard(resume = false) {
    setSetupDismissed(false);
    updateSetupBanner();
    if (resume && typeof window.firstIncompleteWizardStep === 'function') {
        const next = window.firstIncompleteWizardStep({ config, cameras, stations });
        wizardStep = (next === 'api' || next === 'cameras' || next === 'weather' || next === 'done')
            ? next
            : 'timezone';
    } else {
        wizardStep = 'timezone';
    }
    renderWizardStep();
}

function renderWizardStep() {
    switch (wizardStep) {
        case 'api':
            renderWizardAPI();
            break;
        case 'cameras':
            renderWizardCameras();
            break;
        case 'weather':
            renderWizardWeather();
            break;
        case 'done':
            renderWizardDone();
            break;
        case 'timezone':
        default:
            renderWizardTimezone();
            break;
    }
}

function renderWizardTimezone() {
    const current = document.getElementById('timezone')?.value || status?.timezone || 'America/Los_Angeles';
    showModal('Setup - Timezone', `
        <div class="form-section">
            <p class="form-help" style="margin-bottom:var(--space-md)">Step 1 of 4. Set the timezone for your cameras and stations. Later steps are optional.</p>
            <div class="form-group">
                <label for="wizardTimezone">Where are your cameras / stations located?</label>
                <select id="wizardTimezone" class="form-control">
                    ${TIMEZONES.map((tz) => `<option value="${tz.value}" ${tz.value === current ? 'selected' : ''}>${tz.label}</option>`).join('')}
                </select>
            </div>
        </div>
        ${wizardFooter('Continue', 'wizardSaveTimezone()')}
    `);
}

async function wizardSaveTimezone() {
    const timezone = document.getElementById('wizardTimezone')?.value;
    if (!timezone) return;
    try {
        await api('/time', {
            method: 'PUT',
            body: JSON.stringify({ timezone }),
        });
    } catch (err) {
        alert(err.message || String(err));
        return;
    }
    timezoneDirty = false;
    const tzMain = document.getElementById('timezone');
    if (tzMain) tzMain.value = timezone;
    updateSettingsUnsavedHints();
    await loadConfig();
    wizardStep = 'api';
    renderWizardStep();
}

function renderWizardAPI() {
    const hint = config?.api?.key_set
        ? `Current key: ${config.api.key_hint || 'awxb_...'}. Leave blank to keep it.`
        : 'Paste a key from aviationwx.org (awxb_ + 48 characters). Skip if you do not have a key yet.';
    showModal('Setup - AviationWX Link', `
        <div class="form-section">
            <p class="form-help" style="margin-bottom:var(--space-md)">Step 2 of 4 (optional). Connect this bridge to aviationwx.org for health checks and weather uploads. Cameras and image uploads work without a key.</p>
            <div class="form-group">
                <label>
                    <input type="checkbox" id="wizardApiEnabled" ${config?.api?.enabled ? 'checked' : ''}>
                    Enable AviationWX Link
                </label>
            </div>
            <div class="form-group">
                <label for="wizardApiKey">API key</label>
                <input type="password" id="wizardApiKey" class="form-control" autocomplete="off" spellcheck="false"
                       placeholder="Paste awxb_... key">
                <p class="form-help">${escapeHtml(hint)}</p>
            </div>
            <div id="wizardApiResult" class="camera-test-result"></div>
        </div>
        ${wizardFooter('Confirm & continue', 'wizardConfirmAPI()', {
            showSkip: true,
            skipFn: 'wizardSkipAPI()',
            showBack: true,
            backFn: 'wizardGoTimezone()',
        })}
    `);
}

async function wizardSkipAPI() {
    wizardStep = 'cameras';
    renderWizardStep();
}

async function wizardConfirmAPI() {
    const resultDiv = document.getElementById('wizardApiResult');
    const enabled = document.getElementById('wizardApiEnabled')?.checked === true;
    const key = document.getElementById('wizardApiKey')?.value?.trim() || '';
    if (enabled && key && !/^awxb_[A-Za-z0-9]{48}$/.test(key)) {
        if (resultDiv) {
            resultDiv.innerHTML = '<div class="test-result error">API key must be awxb_ followed by exactly 48 letters or digits.</div>';
        }
        return;
    }
    if (enabled && !key && !(config && config.api && config.api.key_set)) {
        if (resultDiv) {
            resultDiv.innerHTML = '<div class="test-result error">Paste an API key, or uncheck Enable, or Skip.</div>';
        }
        return;
    }
    try {
        const body = { api: { enabled } };
        if (key) body.api.key = key;
        await api('/config', { method: 'PUT', body: JSON.stringify(body) });
        apiLinkDirty = false;
        await loadConfig();
        await refreshStatus();
        if (!enabled) {
            wizardStep = 'cameras';
            renderWizardStep();
            return;
        }
        const boot = await api('/test/api-bootstrap', {
            method: 'POST',
            body: JSON.stringify({ key: key || undefined, base_url: config?.api?.base_url || '' }),
        });
        const b = boot.bootstrap;
        if (!b) {
            if (resultDiv) {
                resultDiv.innerHTML = `<div class="test-result error">${escapeHtml(boot.error || 'Connection failed')}</div>`;
            }
            return;
        }
        if (resultDiv) {
            const name = b.airport_name ? ` (${escapeHtml(b.airport_name)})` : '';
            resultDiv.innerHTML = `<div class="test-result success">Connected: ${escapeHtml(b.airport_id || '?')}${name}</div>`;
        }
        setTimeout(() => {
            wizardStep = 'cameras';
            renderWizardStep();
        }, 600);
    } catch (err) {
        if (resultDiv) {
            resultDiv.innerHTML = `<div class="test-result error">${escapeHtml(err.message || String(err))}</div>`;
        }
    }
}

function renderWizardCameras() {
    showModal('Setup - Cameras', `
        <div class="form-section">
            <p class="form-help" style="margin-bottom:var(--space-md)">Step 3 of 4 (optional). Add a camera with its aviationwx.org upload credentials, or skip for a weather-only site.</p>
            <p class="form-help">Configured cameras: <strong>${cameras.length}</strong></p>
        </div>
        ${wizardFooter('Add camera', 'wizardAddCamera()', {
            showSkip: true,
            skipFn: 'wizardSkipCameras()',
            showBack: true,
            backFn: 'wizardGoAPI()',
        })}
    `);
}

function wizardSkipCameras() {
    wizardStep = 'weather';
    renderWizardStep();
}

function wizardAddCamera() {
    closeModal();
    showSection('cameras');
    showAddCamera();
    // After closing camera modal the operator can Resume setup again.
}

function renderWizardWeather() {
    showModal('Setup - Weather', `
        <div class="form-section">
            <p class="form-help" style="margin-bottom:var(--space-md)">Step 4 of 4 (optional). Add a Davis WeatherLink Live station on your local network, or skip. Point the wind vane true north.</p>
            <p class="form-help">Configured stations: <strong>${stations.length}</strong></p>
        </div>
        ${wizardFooter('Add station', 'wizardAddStation()', {
            showSkip: true,
            skipFn: 'wizardFinish()',
            showBack: true,
            backFn: 'wizardGoCameras()',
        })}
    `);
}

function wizardAddStation() {
    closeModal();
    showSection('weather');
    showAddStation();
}

function wizardFinish() {
    setSetupDismissed(true);
    updateSetupBanner();
    renderConfigBanners();
    showModal('Setup complete', `
        <div class="form-section">
            <p style="margin-bottom:var(--space-md)">You can run this setup again anytime from Settings → AviationWX Link → Resume setup.</p>
            <p class="form-help">Point the wind vane true north. If you add weather without an API key, the dashboard will remind you to connect AviationWX Link.</p>
        </div>
        <div style="display:flex;justify-content:flex-end;margin-top:var(--space-lg);">
            <button type="button" class="btn btn-primary" onclick="closeModal()">Done</button>
        </div>
    `);
}

function renderWizardDone() {
    wizardFinish();
}

// Modal management
function showModal(title, content) {
    if (document.getElementById('cameraForm') && cameraFormDirty) {
        if (!confirm('Discard unsaved changes to this camera?')) {
            return;
        }
    }
    cameraFormDirty = false;
    document.getElementById('modalTitle').textContent = title;
    document.getElementById('modalBody').innerHTML = content;
    document.getElementById('modal').style.display = 'flex';
}

function markCameraFormDirtyIfNeeded(e) {
    if (!e.target.closest('#cameraForm')) return;
    cameraFormDirty = true;
}

function closeModal() {
    if (document.getElementById('cameraForm') && cameraFormDirty) {
        if (!confirm('Discard unsaved changes to this camera?')) {
            return;
        }
    }
    cameraFormDirty = false;
    if (lastCameraPreviewUrl) {
        URL.revokeObjectURL(lastCameraPreviewUrl);
        lastCameraPreviewUrl = null;
    }
    document.getElementById('modal').style.display = 'none';
}

// Utilities
function escapeHtml(text) {
    const div = document.createElement('div');
    div.textContent = text;
    // innerHTML leaves double quotes unescaped, but these values are written
    // into quoted attributes; escape them or a saved value can break out.
    return div.innerHTML.replace(/"/g, '&quot;');
}

// Live Logs
let logsBuffer = [];
let logsPaused = false;
let maxLogLines = 500;

function startLiveLogs() {
    // Poll Docker logs every 2 seconds
    setInterval(async () => {
        if (logsPaused || !isAuthenticated()) return;
        
        try {
            const response = await fetchWithAuth('/api/logs?tail=100');
            
            if (response.ok) {
                const logs = await response.text();
                updateLogsDisplay(logs);
            }
        } catch (error) {
            console.error('Failed to fetch logs:', error);
        }
    }, 2000);
}

function updateLogsDisplay(newLogs) {
    if (!newLogs || logsPaused) return;
    
    const container = document.getElementById('logsContainer');
    if (!container) return;
    
    // Replace entire buffer with new logs (they're already newest-first from backend)
    const lines = newLogs.split('\n').filter(l => l.trim());
    logsBuffer = lines;
    
    // Keep only last maxLogLines
    if (logsBuffer.length > maxLogLines) {
        logsBuffer = logsBuffer.slice(-maxLogLines);
    }
    
    // Filter and format logs
    const filters = {
        ERROR: document.getElementById('filterError')?.checked ?? true,
        WARN: document.getElementById('filterWarn')?.checked ?? true,
        INFO: document.getElementById('filterInfo')?.checked ?? true,
        DEBUG: document.getElementById('filterDebug')?.checked ?? false
    };
    
    const html = logsBuffer
        .filter(line => {
            if (line.includes('level=ERROR') && !filters.ERROR) return false;
            if (line.includes('level=WARN') && !filters.WARN) return false;
            if (line.includes('level=INFO') && !filters.INFO) return false;
            if (line.includes('level=DEBUG') && !filters.DEBUG) return false;
            return true;
        })
        .map(line => formatLogLine(line))
        .join('\n');
    
    container.innerHTML = html || '<div style="color: #8b949e;">No logs matching filters</div>';
    
    // Auto-scroll to bottom if not paused
    if (!logsPaused) {
        container.scrollTop = container.scrollHeight;
    }
}

function formatLogLine(line) {
    // Color code by level
    let color = '#e6edf3'; // default
    if (line.includes('level=ERROR')) {
        color = '#f85149'; // red
    } else if (line.includes('level=WARN')) {
        color = '#d29922'; // yellow
    } else if (line.includes('level=INFO')) {
        color = '#58a6ff'; // blue
    } else if (line.includes('level=DEBUG')) {
        color = '#8b949e'; // muted
    }
    
    return `<div style="color: ${color}; margin-bottom: 0.25rem;">${escapeHtml(line)}</div>`;
}

function clearLogs() {
    logsBuffer = [];
    const container = document.getElementById('logsContainer');
    if (container) {
        container.innerHTML = '<div style="color: #8b949e;">Logs cleared. New logs will appear here...</div>';
    }
}

function pauseLogs() {
    logsPaused = !logsPaused;
    const btn = document.getElementById('pauseLogsText');
    if (btn) {
        btn.textContent = logsPaused ? 'Resume' : 'Pause';
    }
}

function updateLogFilters() {
    // Re-render with current buffer
    updateLogsDisplay('');
}

// Keyboard shortcuts
document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
        closeModal();
    }
});

// Periodic refresh (skipped while not authenticated so it cannot 401-storm the login screen)
setInterval(async () => {
    if (isAuthenticated()) {
        await refreshStatus();
    }
}, 30000);

// Smooth image refresh: only when a new successful capture exists (last_success changed)
let imageRefreshIntervals = new Map();
let lastDisplayedSuccessTime = new Map();

function startSmoothImageRefresh() {
    imageRefreshIntervals.forEach((interval) => clearInterval(interval));
    imageRefreshIntervals.clear();

    const cameraIds = new Set();
    document.querySelectorAll('.camera-preview-img[data-camera-id]').forEach((img) => {
        const id = img.dataset.cameraId;
        if (id) cameraIds.add(id);
    });

    cameraIds.forEach((cameraId) => {
        const intervalId = setInterval(() => {
            smoothRefreshImage(cameraId);
        }, 5000);
        imageRefreshIntervals.set(cameraId, intervalId);
    });
}

function smoothRefreshImage(cameraId) {
    if (!isAuthenticated()) return;
    if (!window.shouldRefreshPreview?.(cameraId, lastDisplayedSuccessTime, status)) {
        return;
    }

    const camStats = status?.orchestrator?.camera_stats?.find((cs) => cs.camera_id === cameraId);
    const newSuccessTime = new Date(camStats?.last_success).getTime();

    loadAuthenticatedPreview(cameraId).then(() => {
        if (previewBlobURLs.has(cameraId)) {
            lastDisplayedSuccessTime.set(cameraId, newSuccessTime);
        }
    });
}

// Cleanup on page unload
window.addEventListener('beforeunload', () => {
    imageRefreshIntervals.forEach(interval => clearInterval(interval));
    previewBlobURLs.forEach((url) => URL.revokeObjectURL(url));
    previewBlobURLs.clear();
});

// Update Management
function showUpdateDialog(updateInfo) {
    const bodyFn = window.selfUpdateConfirmMessage;
    const body = typeof bodyFn === 'function'
        ? bodyFn(updateInfo)
        : `Latest version: ${updateInfo.latest_version}`;
    if (confirm(`Update Available\n\n${body}\n\nProceed with update?`)) {
        triggerUpdate();
    }
}

function showManualUpdateDialog(updateInfo) {
    const bodyFn = window.manualUpdateConfirmMessage;
    const body = typeof bodyFn === 'function'
        ? bodyFn(updateInfo)
        : `Version ${updateInfo.latest_version} is available. Update the container with your orchestration tooling.`;
    if (confirm(body)) {
        const urlFn = window.releaseNotesURL;
        const fallbackUrl = window.DEFAULT_RELEASE_NOTES_URL
            || 'https://github.com/alexwitherspoon/aviationwx-bridge/releases';
        const url = typeof urlFn === 'function' ? urlFn(updateInfo) : fallbackUrl;
        window.open(url, '_blank', 'noopener');
    }
}

async function triggerUpdate() {
    try {
        showNotification('Triggering update... This will take 1-2 minutes.', 'info');
        
        const result = await api('/update', {
            method: 'POST',
        });
        
        if (result.status === 'ok') {
            showNotification('Update triggered successfully! The bridge will restart shortly.', 'success');
            
            // Show countdown and wait for bridge to come back
            let countdown = 120; // 2 minutes
            const intervalId = setInterval(() => {
                countdown--;
                showNotification(`Waiting for bridge to restart... ${countdown}s remaining`, 'info');
                
                if (countdown <= 0) {
                    clearInterval(intervalId);
                    showNotification('Update complete! Refreshing page...', 'success');
                    setTimeout(() => location.reload(), 2000);
                }
            }, 1000);
        } else {
            showNotification(`Update failed: ${result.error || 'Unknown error'}`, 'error');
        }
    } catch (err) {
        showNotification(`Update trigger failed: ${err.message}`, 'error');
    }
}

/**
 * Toggle visibility for a password input paired with a Show/Hide button.
 * @param {string} inputId
 * @param {string} buttonId
 * @param {string} [fieldLabel] Human-readable field name for aria-label (e.g. "SFTP password").
 */
function togglePasswordField(inputId, buttonId, fieldLabel) {
    const input = document.getElementById(inputId);
    const btn = document.getElementById(buttonId);
    if (!input || !btn) return;
    const base = (fieldLabel && String(fieldLabel).trim()) || 'Password';
    if (input.type === 'password') {
        input.type = 'text';
        btn.textContent = 'Hide';
        btn.setAttribute('aria-pressed', 'true');
        btn.setAttribute('aria-label', `Hide ${base}`);
    } else {
        input.type = 'password';
        btn.textContent = 'Show';
        btn.setAttribute('aria-pressed', 'false');
        btn.setAttribute('aria-label', `Show ${base}`);
    }
}


