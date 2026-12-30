const UPLOAD_URL = window.location.origin;
let uploadedFiles = [];
let currentLang = 'en';
let serverConfig = null;
let currentUploadMode = 'file'; // 'file' or 'text'
const DEFAULT_STATS_REFRESH_SECONDS = 3600;
const STATS_COUNTER_FIELDS = [
    'uploadCount',
    'uploadBytes',
    'downloadCount',
    'downloadBytes',
    'partialDownloadCount',
    'partialDownloadBytes'
];
let statsDays = 30;
let statsAbortController = null;
let statsPollTimer = null;
let statsLatestPayload = null;

// 格式化字节数为可读字符串
function formatBytes(bytes) {
    if (bytes === 0) return '0B';
    const k = 1024;
    const sizes = ['B', 'KB', 'MB', 'GB', 'TB'];
    const i = Math.floor(Math.log(bytes) / Math.log(k));
    return parseFloat((bytes / Math.pow(k, i)).toFixed(2)) + sizes[i];
}

function formatStatNumber(value) {
    const locale = currentLang === 'zh' ? 'zh-CN' : 'en-US';
    return new Intl.NumberFormat(locale, { maximumFractionDigits: 0 }).format(value);
}

function setLocalizedElementText(element, english, chinese) {
    if (!element) return;
    element.setAttribute('data-en', english);
    element.setAttribute('data-zh', chinese);
    element.textContent = currentLang === 'zh' ? chinese : english;
}

function updateLocalizedAttributes() {
    document.querySelectorAll('[data-en-label][data-zh-label]').forEach(element => {
        const label = element.getAttribute(`data-${currentLang}-label`);
        if (!label) return;
        element.setAttribute('aria-label', label);
        if (element.hasAttribute('title')) {
            element.setAttribute('title', label);
        }
    });
}

function isPlainObject(value) {
    return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function isValidUtcDate(value) {
    if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}$/.test(value)) return false;
    const parsed = new Date(`${value}T00:00:00Z`);
    return !Number.isNaN(parsed.getTime()) && parsed.toISOString().slice(0, 10) === value;
}

function addUtcDays(date, days) {
    const parsed = new Date(`${date}T00:00:00Z`);
    parsed.setUTCDate(parsed.getUTCDate() + days);
    return parsed.toISOString().slice(0, 10);
}

function validateStatsCounters(value, location) {
    if (!isPlainObject(value)) {
        throw new Error(`Invalid statistics response: ${location}`);
    }

    const validated = {};
    STATS_COUNTER_FIELDS.forEach(field => {
        const counter = value[field];
        if (!Number.isSafeInteger(counter) || counter < 0) {
            throw new Error(`Invalid statistics response: ${location}.${field}`);
        }
        validated[field] = counter;
    });
    return validated;
}

function validateTransferStatsPayload(payload, expectedDays) {
    if (!isPlainObject(payload) || !Number.isSafeInteger(payload.days) || payload.days < 1
        || (expectedDays !== 'all' && payload.days !== expectedDays)) {
        throw new Error('Invalid statistics response: days');
    }
    if (!isValidUtcDate(payload.from) || !isValidUtcDate(payload.to)) {
        throw new Error('Invalid statistics response: date range');
    }
    if (!Array.isArray(payload.daily) || !payload.daily.length || payload.daily.length > payload.days
        || (expectedDays !== 'all' && payload.daily.length !== payload.days)) {
        throw new Error('Invalid statistics response: daily');
    }
    if (addUtcDays(payload.from, payload.daily.length - 1) !== payload.to) {
        throw new Error('Invalid statistics response: non-contiguous range');
    }
    if (typeof payload.updatedAt !== 'string' || Number.isNaN(Date.parse(payload.updatedAt))) {
        throw new Error('Invalid statistics response: updatedAt');
    }

    const totals = validateStatsCounters(payload.totals, 'totals');
    if (totals.partialDownloadBytes > totals.downloadBytes) {
        throw new Error('Invalid statistics response: interrupted bytes');
    }
    const totalRequests = totals.uploadCount + totals.downloadCount + totals.partialDownloadCount;
    if (!Number.isSafeInteger(totalRequests)) {
        throw new Error('Invalid statistics response: request total');
    }

    const daily = payload.daily.map((entry, index) => {
        if (!isPlainObject(entry) || entry.date !== addUtcDays(payload.from, index)) {
            throw new Error(`Invalid statistics response: daily[${index}].date`);
        }
        return { date: entry.date, ...validateStatsCounters(entry, `daily[${index}]`) };
    });

    return {
        from: payload.from,
        to: payload.to,
        days: payload.days,
        updatedAt: payload.updatedAt,
        stale: payload.stale === true,
        daily,
        totals
    };
}

function formatStatsTimestamp(value, language) {
    const locale = language === 'zh' ? 'zh-CN' : 'en-US';
    return new Intl.DateTimeFormat(locale, {
        dateStyle: 'medium',
        timeStyle: 'medium'
    }).format(new Date(value));
}

function setStatsStatus(english, chinese, isError = false) {
    const status = document.getElementById('statsStatus');
    setLocalizedElementText(status, english, chinese);
    status.hidden = !english;
    status.classList.toggle('error', isError);
}

function setStatsLoading(isLoading) {
    document.getElementById('statsGrid').setAttribute('aria-busy', String(isLoading));
}

function clearStatsDisplay() {
    document.getElementById('statsCards').replaceChildren();
    document.getElementById('statsSummary').replaceChildren();
    document.getElementById('statsInterruptedNote').hidden = true;
    document.getElementById('statsArchive').hidden = true;
}

function statsVolume(bytes) {
    const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
    let index = 0;
    while (bytes >= 1024 && index < units.length - 1) {
        bytes /= 1024;
        index++;
    }
    return [bytes.toFixed(index === 0 ? 0 : 2), units[index]];
}

function createStatsCard(values, dates, k, name, format, total) {
  const el = document.createElement('article');
  const last = values.length - 1;
  const peak = Math.max(1, ...values);
  const y = i => 96 - values[i] / peak * 88;
  const x = i => last ? 300 * i / last : 0;
  let path = `M0 ${y(0)}`;
  for (let i = 1; i <= last; i++) {
    const bend = .36 * 300 / last;
    path += ` C${x(i-1)+bend} ${y(i-1)} ${x(i)-bend} ${y(i)} ${x(i)} ${y(i)}`;
  }
  const [value, unit] = format(total);
  const arrow = k % 2 ? 'M12 3v12m-5-5 5 5 5-5' : 'M12 15V3m-5 5 5-5 5 5';
  el.innerHTML = `
    <h3><svg aria-hidden="true" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.9" fill="none" stroke-linecap="round" stroke-linejoin="round">
      <path d="${arrow} M4 15v3a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-3"/>
    </svg>${name}</h3>
    <div class="value">${value}<small>${unit}</small></div>
    <div class="plot" tabindex="0" role="slider" aria-label="${currentLang === 'zh' ? '每日' : 'Daily '}${name}" aria-valuemin="1" aria-valuemax="${last+1}" aria-valuenow="${last+1}">
      <svg viewBox="0 0 300 100" preserveAspectRatio="none" aria-hidden="true">
        <defs><linearGradient id="fill${k}" x1="0" y1="0" x2="0" y2="1">
          <stop stop-color="currentColor" stop-opacity=".2"/><stop offset="1" stop-color="currentColor" stop-opacity=".012"/>
        </linearGradient></defs>
        <path d="M0 20H300 M0 60H300" stroke="#e6eaf0" stroke-dasharray="3 3" vector-effect="non-scaling-stroke"/>
        <path d="${path} L300 100H0Z" fill="url(#fill${k})"/>
        <path d="${path}" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" vector-effect="non-scaling-stroke"/>
      </svg>
      <div hidden class="marker"></div><output hidden></output>
    </div>
    <div class="axis"><span>${dates[0]}</span><span>${dates[last]}</span></div>`;
  const plot = el.querySelector('.plot');
  const marker = el.querySelector('.marker');
  const tip = el.querySelector('output');
  let index = last;
  plot.setAttribute('aria-valuetext', `${dates[last]} ${format(values[last]).join(' ').trim()}`);
  function show(i) {
    index = Math.max(0, Math.min(last, i));
    const day = dates[index];
    const amount = format(values[index]).join(' ').trim();
    plot.setAttribute('aria-valuenow', index + 1);
    plot.setAttribute('aria-valuetext', `${day} ${amount}`);
    marker.hidden = tip.hidden = false;
    marker.style.left = `${x(index) / 3}%`;
    marker.style.setProperty('--y', `${y(index)}%`);
    tip.innerHTML = `<span>${day}</span>${amount}`;
    const w = plot.clientWidth;
    tip.style.left = `${Math.max(0, Math.min(w - tip.offsetWidth, w * x(index) / 300 - tip.offsetWidth / 2))}px`;
  }
  function point(event) {
    const box = plot.getBoundingClientRect();
    show(Math.round((event.clientX - box.left) * last / box.width));
  }
  function hide() { marker.hidden = tip.hidden = true; }
  plot.onpointermove = plot.onpointerdown = point;
  plot.onpointerleave = e => { if (e.pointerType !== 'touch') hide(); };
  plot.onblur = plot.onpointercancel = hide;
  plot.onfocus = () => show(index);
  plot.onkeydown = e => {
    const keys = { ArrowLeft: index-1, ArrowRight: index+1, ArrowUp: index+1, ArrowDown: index-1, Home: 0, End: last };
    if (e.key === 'Escape') hide();
    if (Object.hasOwn(keys, e.key)) {
      e.preventDefault();
      show(keys[e.key]);
    }
  };
  return el;
}

function renderStatsValues({ totals, daily }) {
  const zh = currentLang === 'zh';
  const names = zh ? ['上传次数', '下载次数', '上传流量', '下载流量'] : ['Uploads', 'Downloads', 'Uploaded', 'Downloaded'];
  const metrics = row => [row.uploadCount, row.downloadCount + row.partialDownloadCount, row.uploadBytes, row.downloadBytes];
  const counts = n => [formatStatNumber(n), zh ? '次' : ''];
  const dates = daily.map(({ date }) => daily.length > 365 ? date : date.slice(5).split('-').map(Number).join('/'));
  const rows = daily.map(metrics);
  const totalsByCard = metrics(totals);
  const requests = formatStatNumber(totalsByCard[0] + totalsByCard[1]);
  const [traffic, unit] = statsVolume(totals.uploadBytes + totals.downloadBytes);
  const summary = document.getElementById('statsSummary');
  summary.innerHTML = `${zh ? '合计' : 'Total'} <b>${requests}</b> ${zh ? '次' : 'requests'}<span></span><b>${traffic}</b> ${unit}`;
  const grid = document.getElementById('statsCards');
  grid.replaceChildren(...names.map((name, k) => createStatsCard(
    rows.map(row => row[k]), dates, k, name, k < 2 ? counts : statsVolume, totalsByCard[k]
  )));

    const note = document.getElementById('statsInterruptedNote');
    note.hidden = !totals.partialDownloadCount;
    if (!note.hidden) {
        const count = formatStatNumber(totals.partialDownloadCount);
        const bytes = statsVolume(totals.partialDownloadBytes).join(' ');
        setLocalizedElementText(note, `Downloads include ${count} interrupted transfers (${bytes}).`,
            `下载数据包含 ${count} 次中断请求，已传输 ${bytes}。`);
    }
}

function renderTransferStats(payload) {
    // Avoid resetting keyboard focus and hover tooltips on unchanged polling responses.
    if (!statsLatestPayload || JSON.stringify(payload.daily) !== JSON.stringify(statsLatestPayload.daily)
        || JSON.stringify(payload.totals) !== JSON.stringify(statsLatestPayload.totals)) {
        renderStatsValues(payload);
    }
    statsLatestPayload = payload;
    const archive = document.getElementById('statsArchive');
    const all = statsDays === 'all';
    const range = `${payload.from} – ${payload.to}`;
    setLocalizedElementText(archive,
        `Updated daily · Through ${payload.to} UTC` + (all ? ` · All-time totals; charts cover ${range} only.` : ''),
        `每日更新 · 截至 ${payload.to} UTC` + (all ? ` · 数值为永久累计，图表仅显示 ${range} 的明细。` : ''));
    archive.hidden = false;
    if (payload.stale) {
        setStatsStatus('Showing an older cached archive.', '当前显示较早的归档缓存。');
    } else {
        setStatsStatus('', '');
    }
}

function abortStatsRequest() {
    if (!statsAbortController) return;
    statsAbortController.abort();
    statsAbortController = null;
}

function stopStatsPolling() {
    if (!statsPollTimer) return;
    clearInterval(statsPollTimer);
    statsPollTimer = null;
}

function statsPanelIsOpen() {
    return !document.getElementById('statsPanel').hidden && !document.getElementById('statsGrid').hidden;
}

async function fetchTransferStats(force = false) {
    if (!statsPanelIsOpen() || document.visibilityState !== 'visible') return;
    if (statsAbortController) {
        if (!force) return;
        abortStatsRequest();
    }

    const requestedDays = statsDays;
    const controller = new AbortController();
    statsAbortController = controller;
    setStatsLoading(true);
    if (!statsLatestPayload) {
        setStatsStatus('Loading statistics…', '正在加载统计…');
    }

    try {
        const response = await fetch(`${UPLOAD_URL}/api/stats?days=${requestedDays}`, {
            headers: { Accept: 'application/json' },
            signal: controller.signal
        });
        if (statsAbortController !== controller || requestedDays !== statsDays) return;
        if (response.status === 404) {
            document.getElementById('statsPanel').hidden = true;
            stopStatsPolling();
            return;
        }
        if (response.status === 204) {
            statsLatestPayload = null;
            clearStatsDisplay();
            setStatsStatus('Updated daily · Waiting for the first archive.', '每日更新 · 等待首次归档。');
            return;
        }
        if (!response.ok) {
            throw new Error(`Statistics request failed with ${response.status}`);
        }
        const payload = validateTransferStatsPayload(await response.json(), requestedDays);
        if (statsAbortController !== controller || requestedDays !== statsDays) return;
        renderTransferStats(payload);
    } catch (error) {
        if (error.name === 'AbortError') return;
        console.error('Failed to fetch transfer statistics:', error);
        if (statsAbortController !== controller || requestedDays !== statsDays) return;
        if (statsLatestPayload) {
            const englishTimestamp = formatStatsTimestamp(statsLatestPayload.updatedAt, 'en');
            const chineseTimestamp = formatStatsTimestamp(statsLatestPayload.updatedAt, 'zh');
            setStatsStatus(
                `Refresh unavailable. Showing data updated ${englishTimestamp}.`,
                `暂时无法刷新，当前显示更新于 ${chineseTimestamp} 的数据。`,
                true
            );
        } else {
            setStatsStatus(
                'Statistics are temporarily unavailable. Uploading still works.',
                '统计暂时不可用，文件上传不受影响。',
                true
            );
        }
    } finally {
        if (statsAbortController === controller) {
            statsAbortController = null;
            setStatsLoading(false);
        }
    }
}

function startStatsPolling() {
    stopStatsPolling();
    if (!statsPanelIsOpen() || document.visibilityState !== 'visible') return;
    const seconds = serverConfig?.statsRefreshSeconds;
    const interval = Number.isSafeInteger(seconds) && seconds > 0 ? seconds : DEFAULT_STATS_REFRESH_SECONDS;
    statsPollTimer = setInterval(() => fetchTransferStats(false), Math.min(interval * 1000, 2147483647));
}

function setStatsDays(nextDays) {
    if (![7, 30, 90, 'all'].includes(nextDays)) return;
    if (nextDays !== statsDays) {
        statsDays = nextDays;
        statsLatestPayload = null;
        clearStatsDisplay();
        document.querySelectorAll('.stats-range-button').forEach(button => {
            button.setAttribute('aria-pressed', String(button.dataset.days === String(statsDays)));
        });
    } else if (statsPanelIsOpen()) {
        return;
    }
    setStatsExpanded(true);
}

function setStatsExpanded(expanded) {
    const toggle = document.getElementById('statsToggle');
    document.getElementById('statsGrid').hidden = !expanded;
    toggle.setAttribute('aria-expanded', String(expanded));
    toggle.dataset.enLabel = expanded ? 'Collapse statistics' : 'Expand statistics';
    toggle.dataset.zhLabel = expanded ? '收起统计' : '展开统计';
    toggle.setAttribute('aria-label', toggle.getAttribute(`data-${currentLang}-label`));
    if (expanded) {
        fetchTransferStats(true);
        startStatsPolling();
    } else {
        abortStatsRequest();
        stopStatsPolling();
        setStatsLoading(false);
    }
}

function handleStatsVisibilityChange() {
    if (document.visibilityState === 'hidden') {
        abortStatsRequest();
        stopStatsPolling();
        setStatsLoading(false);
        return;
    }
    if (statsPanelIsOpen()) {
        fetchTransferStats(true);
        startStatsPolling();
    }
}

function initTransferStats() {
    const statsGrid = document.getElementById('statsGrid');
    const statsPanel = document.getElementById('statsPanel');
    if (!statsGrid || !statsPanel) return;
    statsPanel.hidden = serverConfig?.statsEnabled === false;
    if (statsPanel.hidden) return;

    document.querySelectorAll('.stats-range-button').forEach(button => {
        button.addEventListener('click', () => setStatsDays(button.dataset.days === 'all' ? 'all' : Number(button.dataset.days)));
    });
    document.getElementById('statsToggle').addEventListener('click', () => setStatsExpanded(!statsPanelIsOpen()));
    document.addEventListener('visibilitychange', handleStatsVisibilityChange);
    setStatsExpanded(true);
}

// Fetch server configuration
async function fetchServerConfig() {
    try {
        const response = await fetch(`${UPLOAD_URL}/api/config`);
        if (response.ok) {
            serverConfig = await response.json();
            updateMaxExpirationDisplay();
            updateMaxFileSizeDisplay();
            applyPasswordRequirement();
            updateDedupNotice();
        }
    } catch (error) {
        console.error('Failed to fetch server configuration:', error);
    }
}

function updateDedupNotice() {
    const dedupNotice = document.getElementById('dedupNotice');
    if (dedupNotice) {
        dedupNotice.style.display = serverConfig?.enableDedup === true ? 'block' : 'none';
    }
}

// Update maximum expiration time display
function updateMaxExpirationDisplay() {
    if (!serverConfig || !serverConfig.maxAgeForMultiDownload) return;

    const maxExpirationSeconds = serverConfig.maxAgeForMultiDownload;
    let value = maxExpirationSeconds;
    let unit = 'seconds';
    let unitZh = '秒';

    if (maxExpirationSeconds % 86400 === 0) {
        value = maxExpirationSeconds / 86400;
        unit = 'days';
        unitZh = '天';
    } else if (maxExpirationSeconds % 3600 === 0) {
        value = maxExpirationSeconds / 3600;
        unit = 'hours';
        unitZh = '小时';
    } else if (maxExpirationSeconds % 60 === 0) {
        value = maxExpirationSeconds / 60;
        unit = 'minutes';
        unitZh = '分钟';
    }

    const maxExpirationInfo = document.getElementById('maxExpirationInfo');
    if (maxExpirationInfo) {
        const langText = maxExpirationInfo.querySelector('.lang-text');
        if (langText) {
            const maxTextEn = `💡 Maximum allowed: ${value} ${unit}`;
            const maxTextZh = `💡 最大允许值: ${value}${unitZh}`;

            langText.setAttribute('data-en', maxTextEn);
            langText.setAttribute('data-zh', maxTextZh);
            langText.textContent = currentLang === 'zh' ? maxTextZh : maxTextEn;
        }
    }
}

// Update maximum file size display
function updateMaxFileSizeDisplay() {
    if (!serverConfig || !serverConfig.maxUploadSize) return;

    const maxSizeBytes = serverConfig.maxUploadSize;
    const maxSizeText = formatBytes(maxSizeBytes);

    // Update upload area max size display
    const maxFileSizeInfo = document.getElementById('maxFileSizeInfo');
    if (maxFileSizeInfo) {
        const langText = maxFileSizeInfo.querySelector('.lang-text');
        if (langText) {
            const maxTextEn = `Max: ${maxSizeText}`;
            const maxTextZh = `最大: ${maxSizeText}`;

            langText.setAttribute('data-en', maxTextEn);
            langText.setAttribute('data-zh', maxTextZh);
            langText.textContent = currentLang === 'zh' ? maxTextZh : maxTextEn;
        }
    }

    // Update features section max file size display
    const maxFileSizeFeature = document.getElementById('maxFileSizeFeature');
    if (maxFileSizeFeature) {
        const featureTextEn = `Supports files up to ${maxSizeText} in size`;
        const featureTextZh = `支持最大 ${maxSizeText} 的文件`;

        maxFileSizeFeature.setAttribute('data-en', featureTextEn);
        maxFileSizeFeature.setAttribute('data-zh', featureTextZh);
        maxFileSizeFeature.textContent = currentLang === 'zh' ? featureTextZh : featureTextEn;
    }
}

function applyPasswordRequirement() {
    const usePasswordCheckbox = document.getElementById('usePassword');
    const passwordContainer = document.getElementById('passwordContainer');
    const passwordInput = document.getElementById('passwordInput');
    const passwordNotice = document.getElementById('passwordNotice');
    const passwordLabel = usePasswordCheckbox?.closest('.checkbox-label');
    const passwordLabelTexts = passwordLabel ? passwordLabel.querySelectorAll('.lang-text') : null;
    const passwordNoticeText = passwordNotice ? passwordNotice.querySelector('.lang-text') : null;

    if (!usePasswordCheckbox || !passwordContainer || !passwordInput) {
        return;
    }

    const isRequired = Boolean(serverConfig && serverConfig.needPassword);

    // Cache default translations for later restoration
    if (passwordNoticeText) {
        if (!passwordNoticeText.dataset.enDefault) {
            passwordNoticeText.dataset.enDefault = passwordNoticeText.getAttribute('data-en') || '';
        }
        if (!passwordNoticeText.dataset.zhDefault) {
            passwordNoticeText.dataset.zhDefault = passwordNoticeText.getAttribute('data-zh') || '';
        }
    }
    if (passwordLabelTexts && passwordLabelTexts.length > 0) {
        const labelMainText = passwordLabelTexts[0];
        if (labelMainText && !labelMainText.dataset.enDefault) {
            labelMainText.dataset.enDefault = labelMainText.getAttribute('data-en') || '';
        }
        if (labelMainText && !labelMainText.dataset.zhDefault) {
            labelMainText.dataset.zhDefault = labelMainText.getAttribute('data-zh') || '';
        }
        if (passwordLabelTexts.length > 1) {
            const tooltipText = passwordLabelTexts[1];
            if (tooltipText && !tooltipText.dataset.enDefault) {
                tooltipText.dataset.enDefault = tooltipText.getAttribute('data-en') || '';
            }
            if (tooltipText && !tooltipText.dataset.zhDefault) {
                tooltipText.dataset.zhDefault = tooltipText.getAttribute('data-zh') || '';
            }
        }
    }

    if (isRequired) {
        usePasswordCheckbox.checked = true;
        usePasswordCheckbox.disabled = true;
        if (passwordLabel) {
            passwordLabel.classList.add('disabled');
        }
        passwordContainer.style.display = 'block';
        passwordInput.setAttribute('aria-required', 'true');
        updatePasswordPlaceholder();

        if (passwordNoticeText) {
            passwordNoticeText.setAttribute('data-en', '⚠️ Password required: The server enforces uploads to include the configured password');
            passwordNoticeText.setAttribute('data-zh', '⚠️ 必须输入密码：服务器要求上传时提供配置的密码');
            passwordNoticeText.textContent = currentLang === 'zh'
                ? passwordNoticeText.getAttribute('data-zh')
                : passwordNoticeText.getAttribute('data-en');
        }

        if (passwordLabelTexts && passwordLabelTexts.length > 0) {
            const labelMainText = passwordLabelTexts[0];
            labelMainText.setAttribute('data-en', 'Server password required');
            labelMainText.setAttribute('data-zh', '服务器要求必须输入密码');
            labelMainText.textContent = currentLang === 'zh'
                ? labelMainText.getAttribute('data-zh')
                : labelMainText.getAttribute('data-en');

            if (passwordLabelTexts.length > 1) {
                const tooltipText = passwordLabelTexts[1];
                tooltipText.setAttribute('data-en', 'Every upload must include the configured server password');
                tooltipText.setAttribute('data-zh', '每次上传都必须填写服务器配置的密码');
                tooltipText.textContent = currentLang === 'zh'
                    ? tooltipText.getAttribute('data-zh')
                    : tooltipText.getAttribute('data-en');
            }
        }
    } else {
        usePasswordCheckbox.disabled = false;
        if (passwordLabel) {
            passwordLabel.classList.remove('disabled');
        }

        if (passwordNoticeText) {
            const enDefault = passwordNoticeText.dataset.enDefault || passwordNoticeText.getAttribute('data-en') || '';
            const zhDefault = passwordNoticeText.dataset.zhDefault || passwordNoticeText.getAttribute('data-zh') || '';
            passwordNoticeText.setAttribute('data-en', enDefault);
            passwordNoticeText.setAttribute('data-zh', zhDefault);
            passwordNoticeText.textContent = currentLang === 'zh' ? zhDefault : enDefault;
        }

        if (passwordLabelTexts && passwordLabelTexts.length > 0) {
            const labelMainText = passwordLabelTexts[0];
            const enDefault = labelMainText.dataset.enDefault || labelMainText.getAttribute('data-en') || '';
            const zhDefault = labelMainText.dataset.zhDefault || labelMainText.getAttribute('data-zh') || '';
            labelMainText.setAttribute('data-en', enDefault);
            labelMainText.setAttribute('data-zh', zhDefault);
            labelMainText.textContent = currentLang === 'zh' ? zhDefault : enDefault;

            if (passwordLabelTexts.length > 1) {
                const tooltipText = passwordLabelTexts[1];
                const tooltipEnDefault = tooltipText.dataset.enDefault || tooltipText.getAttribute('data-en') || '';
                const tooltipZhDefault = tooltipText.dataset.zhDefault || tooltipText.getAttribute('data-zh') || '';
                tooltipText.setAttribute('data-en', tooltipEnDefault);
                tooltipText.setAttribute('data-zh', tooltipZhDefault);
                tooltipText.textContent = currentLang === 'zh'
                    ? tooltipZhDefault
                    : tooltipEnDefault;
            }
        }

        // Keep password container visibility aligned with current checkbox state
        passwordInput.removeAttribute('aria-required');

        if (usePasswordCheckbox.checked) {
            passwordContainer.style.display = 'block';
            updatePasswordPlaceholder();
        } else {
            passwordContainer.style.display = 'none';
            passwordInput.value = '';
            passwordInput.style.borderColor = '#ddd';
            passwordInput.style.boxShadow = 'none';
        }
    }
}

// Language detection and switching
function detectLanguage() {
    const browserLang = navigator.language || navigator.userLanguage;
    // Check if browser language is Chinese
    if (browserLang.toLowerCase().includes('zh')) {
        return 'zh';
    }
    return 'en';
}

function switchLanguage(lang) {
    currentLang = lang;
    // Update all elements with lang-text class
    document.querySelectorAll('.lang-text').forEach(element => {
        const text = element.getAttribute('data-' + lang);
        if (text) {
            element.textContent = text;
        }
    });
    // Update code blocks
    document.querySelectorAll('.lang-code').forEach(element => {
        const text = element.getAttribute('data-' + lang);
        if (text) {
            element.textContent = text;
        }
    });
    updateLocalizedAttributes();
    // Update password placeholder if password container is visible
    const passwordContainer = document.getElementById('passwordContainer');
    if (passwordContainer.style.display !== 'none') {
        updatePasswordPlaceholder();
    }
    // Update max expiration display after language switch
    updateMaxExpirationDisplay();
    // Update max file size display after language switch
    updateMaxFileSizeDisplay();
    // Update text input placeholder after language switch
    updateTextInputPlaceholder();
    // Update expiration placeholder after language switch
    updateExpirationPlaceholder();
    if (statsLatestPayload) {
        renderStatsValues(statsLatestPayload);
    }
}

// Switch upload mode between file and text
function switchUploadMode(mode) {
    currentUploadMode = mode;
    const fileContainer = document.getElementById('uploadContainer');
    const textContainer = document.getElementById('textUploadContainer');
    const fileModeBtn = document.getElementById('fileModeBtn');
    const textModeBtn = document.getElementById('textModeBtn');

    if (mode === 'file') {
        fileContainer.style.display = 'block';
        textContainer.style.display = 'none';
        fileModeBtn.classList.add('active');
        textModeBtn.classList.remove('active');
    } else {
        fileContainer.style.display = 'none';
        textContainer.style.display = 'block';
        fileModeBtn.classList.remove('active');
        textModeBtn.classList.add('active');
    }
}

// Handle text upload
function handleTextUpload() {
    const textInput = document.getElementById('textInput');
    const text = textInput.value.trim();

    if (!text) {
        const errorMsg = currentLang === 'zh'
            ? '请输入要分享的文本内容'
            : 'Please enter text content to share';
        showStatus(errorMsg, 'error');
        return;
    }

    // Check if password protection is enabled but no password provided
    const usePassword = document.getElementById('usePassword')?.checked;
    const requirePassword = Boolean(serverConfig?.needPassword);
    const passwordInput = document.getElementById('passwordInput');
    if ((requirePassword || usePassword) && (!passwordInput || !passwordInput.value.trim())) {
        const errorMsg = currentLang === 'zh'
            ? '请输入密码以启用密码保护。'
            : 'Please enter a password to enable password protection.';
        showStatus(errorMsg, 'error');
        return;
    }

    uploadText(text);
}

// Upload text content
async function uploadText(text, maxRetries = 3) {
    const uploadingMsg = currentLang === 'zh'
        ? '正在上传文本...'
        : 'Uploading text...';
    showStatus(uploadingMsg, 'uploading');
    showProgress();

    let lastError;
    for (let attempt = 1; attempt <= maxRetries; attempt++) {
        try {
            const response = await uploadTextWithProgress(text, (progress) => {
                updateProgress(progress);
            });

            if (response.status === 200) {
                const responseUrl = response.responseText.trim();
                if (/^https?:\/\//i.test(responseUrl)) {
                    hideProgress();
                    // 根据是否设置了有效期显示不同的成功消息
                    const useExpiration = document.getElementById('useExpiration')?.checked;
                    let successMsg;
                    if (useExpiration) {
                        const setExpirationBtn = document.getElementById('setExpirationBtn');
                        const expirationSeconds = setExpirationBtn.getAttribute('data-expiration-seconds');

                        if (expirationSeconds) {
                            const seconds = parseInt(expirationSeconds);
                            let value = seconds;
                            let unit = 'seconds';

                            if (seconds % 86400 === 0) {
                                value = seconds / 86400;
                                unit = 'days';
                            } else if (seconds % 3600 === 0) {
                                value = seconds / 3600;
                                unit = 'hours';
                            } else if (seconds % 60 === 0) {
                                value = seconds / 60;
                                unit = 'minutes';
                            }

                            let expirationString = currentLang === 'zh'
                                ? `${value}${unit}`
                                : `${value} ${unit}`;

                            successMsg = currentLang === 'zh'
                                ? `文本上传成功！(有效期: ${expirationString})`
                                : `Text uploaded successfully! (Expiration: ${expirationString})`;
                        } else {
                            successMsg = currentLang === 'zh'
                                ? `文本上传成功！(默认有效期: 1小时)`
                                : `Text uploaded successfully! (Default expiration: 1 hour)`;
                        }
                    } else {
                        successMsg = currentLang === 'zh'
                            ? `文本上传成功！(一次性下载)`
                            : `Text uploaded successfully! (One-time download)`;
                    }
                    showStatus(successMsg, 'success');
                    // 提取纯URL（去除警告信息）
                    const cleanUrl = responseUrl.split('\n')[0];
                    const usePassword = document.getElementById('usePassword')?.checked;
                    addFileToList('text.txt', cleanUrl, usePassword);
                    uploadedFiles.push({ name: 'text.txt', url: cleanUrl, passwordProtected: usePassword });

                    // Clear text input after successful upload
                    document.getElementById('textInput').value = '';
                    return;
                } else {
                    const errorMsg = currentLang === 'zh'
                        ? '上传完成但收到意外响应'
                        : 'Upload completed but received unexpected response';
                    throw new Error(errorMsg);
                }
            } else if (response.status === 401) {
                hideProgress();
                const passwordErrorMsg = currentLang === 'zh'
                    ? '密码错误，请检查您输入的密码是否与服务器配置的PASSWORD环境变量相同'
                    : 'Password error, please check that the password you entered matches the PASSWORD environment variable configured on the server';
                showStatus(passwordErrorMsg, 'error');
                return;
            } else if (response.status === 429) {
                // 限流不重试，避免加剧限流
                hideProgress();
                const rateLimitMsg = currentLang === 'zh'
                    ? '上传过于频繁，请稍后再试'
                    : 'Too many uploads, please try again later';
                showStatus(rateLimitMsg, 'error');
                return;
            } else {
                throw new Error(`Server returned status ${response.status}`);
            }
        } catch (error) {
            lastError = error;
            console.log(`Upload failed (attempt ${attempt}/${maxRetries}):`, error);

            if (attempt < maxRetries) {
                const delay = Math.pow(2, attempt - 1) * 1000;
                console.log(`Retrying in ${delay/1000} seconds...`);
                const retryMsg = currentLang === 'zh'
                    ? `上传失败，${delay/1000} 秒后重试...`
                    : `Upload failed, retrying in ${delay/1000} seconds...`;
                showStatus(retryMsg, 'uploading');
                await new Promise(resolve => setTimeout(resolve, delay));
            }
        }
    }

    hideProgress();
    const failedMsg = currentLang === 'zh'
        ? `上传文本失败，已重试 ${maxRetries} 次。错误：${lastError.message}`
        : `Failed to upload text after ${maxRetries} attempts. Error: ${lastError.message}`;
    showStatus(failedMsg, 'error');
}

// Upload text with progress tracking
function uploadTextWithProgress(text, onProgress) {
    return new Promise((resolve, reject) => {
        const xhr = new XMLHttpRequest();

        // Upload progress
        xhr.upload.addEventListener('progress', function(e) {
            if (e.lengthComputable) {
                const percentComplete = (e.loaded / e.total) * 100;
                onProgress(percentComplete);
            }
        });

        // Upload complete
        xhr.addEventListener('load', function() {
            resolve({
                status: xhr.status,
                responseText: xhr.responseText
            });
        });

        // Upload error
        xhr.addEventListener('error', function() {
            reject(new Error('Network error occurred'));
        });

        // Check if short URL option is selected
        const useShortUrl = document.getElementById('useShortUrl')?.checked;
        const uploadPath = useShortUrl ? `${UPLOAD_URL}/short` : `${UPLOAD_URL}/`;

        // Check if password protection is enabled
        const usePassword = document.getElementById('usePassword')?.checked;
        const passwordInput = document.getElementById('passwordInput');

        // Check if expiration is set
        const useExpiration = document.getElementById('useExpiration')?.checked;

        // Use POST method for text upload
        xhr.open('POST', uploadPath);
        xhr.setRequestHeader('Content-Type', 'application/x-www-form-urlencoded');

        // Add Authorization header if password is provided
        if (usePassword && passwordInput.value) {
            xhr.setRequestHeader('Authorization', passwordInput.value);
        }

        // Add expiration header if expiration is set
        if (useExpiration) {
            const setExpirationBtn = document.getElementById('setExpirationBtn');
            let expirationSeconds = setExpirationBtn.getAttribute('data-expiration-seconds');

            // If no expiration time was explicitly set, use default (1 hour)
            if (!expirationSeconds) {
                expirationSeconds = '3600';
            }

            xhr.setRequestHeader('X-Expiration-Seconds', expirationSeconds);
        }

        // Send text as form data
        xhr.send(text);
    });
}

// Initialize language on page load
document.addEventListener('DOMContentLoaded', function() {
    currentLang = detectLanguage();
    switchLanguage(currentLang);
    fetchServerConfig().then(initTransferStats);

    // Set up password checkbox functionality
    const usePasswordCheckbox = document.getElementById('usePassword');
    const passwordContainer = document.getElementById('passwordContainer');
    const passwordInput = document.getElementById('passwordInput');

    usePasswordCheckbox.addEventListener('change', function() {
        if (this.checked) {
            passwordContainer.style.display = 'block';
            // Update placeholder text based on language
            updatePasswordPlaceholder();
            // Focus on password input
            setTimeout(() => passwordInput.focus(), 100);
        } else {
            passwordContainer.style.display = 'none';
            passwordInput.value = '';
        }
    });

    // Add visual feedback for password input
    passwordInput.addEventListener('input', function() {
        if (this.value.trim()) {
            this.style.borderColor = '#28a745';
            this.style.boxShadow = '0 0 0 2px rgba(40, 167, 69, 0.1)';
        } else {
            this.style.borderColor = '#ddd';
            this.style.boxShadow = 'none';
        }
    });

    // Set up expiration checkbox functionality
    const useExpirationCheckbox = document.getElementById('useExpiration');
    const expirationContainer = document.getElementById('expirationContainer');

    useExpirationCheckbox.addEventListener('change', function() {
        if (this.checked) {
            expirationContainer.style.display = 'block';
        } else {
            expirationContainer.style.display = 'none';
        }
    });

    // Set up expiration button functionality
    const setExpirationBtn = document.getElementById('setExpirationBtn');
    const expirationResult = document.getElementById('expirationResult');
    const expirationInput = document.getElementById('expirationInput');
    const expirationUnit = document.getElementById('expirationUnit');

    setExpirationBtn.addEventListener('click', function() {
        const value = parseInt(expirationInput.value);
        const unit = expirationUnit.value;

        if (value > 0) {
            // Store expiration time in seconds in a global/alternative way
            let seconds = 0;
            switch(unit) {
                case 'seconds':
                    seconds = value;
                    break;
                case 'minutes':
                    seconds = value * 60;
                    break;
                case 'hours':
                    seconds = value * 3600;
                    break;
                case 'days':
                    seconds = value * 86400;
                    break;
            }

            // Store in a data attribute for reliable access
            setExpirationBtn.setAttribute('data-expiration-seconds', seconds);

            // Show success message
            expirationResult.style.display = 'block';
            setTimeout(() => {
                expirationResult.style.display = 'none';
            }, 2000);
        }
    });

    // Update expiration placeholder based on language
    updateExpirationPlaceholder();

    // Update text input placeholder based on language
    updateTextInputPlaceholder();
});

function updateTextInputPlaceholder() {
    const textInput = document.getElementById('textInput');
    if (textInput) {
        const enPlaceholder = textInput.getAttribute('data-en-placeholder');
        const zhPlaceholder = textInput.getAttribute('data-zh-placeholder');
        textInput.placeholder = currentLang === 'zh' ? zhPlaceholder : enPlaceholder;
    }
}

function updatePasswordPlaceholder() {
    const passwordInput = document.getElementById('passwordInput');
    const enPlaceholder = passwordInput.getAttribute('data-en-placeholder');
    const zhPlaceholder = passwordInput.getAttribute('data-zh-placeholder');
    passwordInput.placeholder = currentLang === 'zh' ? zhPlaceholder : enPlaceholder;

    // Update password notice text
    const passwordNotice = document.getElementById('passwordNotice');
    if (passwordNotice) {
        const noticeText = passwordNotice.querySelector('.lang-text');
        if (noticeText) {
            const enText = noticeText.getAttribute('data-en');
            const zhText = noticeText.getAttribute('data-zh');
            noticeText.textContent = currentLang === 'zh' ? zhText : enText;
        }
    }
}

function updateExpirationPlaceholder() {
    const expirationInput = document.getElementById('expirationInput');
    const enPlaceholder = expirationInput.getAttribute('data-en-placeholder');
    const zhPlaceholder = expirationInput.getAttribute('data-zh-placeholder');
    expirationInput.placeholder = currentLang === 'zh' ? zhPlaceholder : enPlaceholder;

    // Update expiration units text
    const expirationUnit = document.getElementById('expirationUnit');
    const optionSeconds = expirationUnit.querySelector('option[value="seconds"]');
    const optionMinutes = expirationUnit.querySelector('option[value="minutes"]');
    const optionHours = expirationUnit.querySelector('option[value="hours"]');
    const optionDays = expirationUnit.querySelector('option[value="days"]');

    if (currentLang === 'zh') {
        optionSeconds.textContent = '秒';
        optionMinutes.textContent = '分钟';
        optionHours.textContent = '小时';
        optionDays.textContent = '天';
    } else {
        optionSeconds.textContent = 'seconds';
        optionMinutes.textContent = 'minutes';
        optionHours.textContent = 'hours';
        optionDays.textContent = 'days';
    }
}

// Get DOM elements
const uploadContainer = document.getElementById('uploadContainer');
const uploadStatus = document.getElementById('uploadStatus');
const progressBar = document.getElementById('progressBar');
const progressFill = document.getElementById('progressFill');
const fileList = document.getElementById('fileList');

// Drag and drop event handlers
uploadContainer.addEventListener('dragover', handleDragOver);
uploadContainer.addEventListener('dragleave', handleDragLeave);
uploadContainer.addEventListener('drop', handleDrop);

function handleDragOver(e) {
    e.preventDefault();
    e.stopPropagation();
    uploadContainer.classList.add('dragging');
}

function handleDragLeave(e) {
    e.preventDefault();
    e.stopPropagation();
    uploadContainer.classList.remove('dragging');
}

function handleDrop(e) {
    e.preventDefault();
    e.stopPropagation();
    uploadContainer.classList.remove('dragging');

    const files = e.dataTransfer.files;
    if (files.length > 0) {
        handleFiles(files);
    }
}

function handleFileSelect(e) {
    const files = e.target.files;
    if (files.length > 0) {
        handleFiles(files);
    }
}

function handleFiles(files) {
    for (let i = 0; i < files.length; i++) {
        uploadFile(files[i]);
    }
}

function showStatus(message, type) {
    uploadStatus.textContent = message;
    uploadStatus.className = 'upload-status ' + type;
    uploadStatus.style.display = 'block';
}

function hideStatus() {
    uploadStatus.style.display = 'none';
}

function showProgress() {
    progressBar.style.display = 'block';
    progressFill.style.width = '0%';
}

function updateProgress(percent) {
    progressFill.style.width = percent + '%';
}

function hideProgress() {
    progressBar.style.display = 'none';
}

async function uploadFile(file) {
    if (!serverConfig) await fetchServerConfig();
    // Check file size limit using server configuration
    const maxFileSize = serverConfig?.maxUploadSize || (5 * 1024 * 1024 * 1024); // Default 5GB if config not loaded
    if (file.size > maxFileSize) {
        const maxSizeText = formatBytes(maxFileSize);
        const errorMsg = currentLang === 'zh'
            ? `文件 ${file.name} 超过 ${maxSizeText} 大小限制。`
            : `File ${file.name} exceeds ${maxSizeText} size limit.`;
        showStatus(errorMsg, 'error');
        return;
    }

    // Check if password protection is enabled but no password provided
    const usePassword = document.getElementById('usePassword')?.checked;
    const requirePassword = Boolean(serverConfig?.needPassword);
    const passwordInput = document.getElementById('passwordInput');
    if ((requirePassword || usePassword) && (!passwordInput || !passwordInput.value.trim())) {
        const errorMsg = currentLang === 'zh'
            ? '请输入密码以启用密码保护。'
            : 'Please enter a password to enable password protection.';
        showStatus(errorMsg, 'error');
        return;
    }

    if (serverConfig?.resumable && file.size > (serverConfig.resumableThreshold || 32 * 1024 * 1024)
        && window.startResumableUpload) {
        return window.startResumableUpload(file);
    }
    return uploadSimpleFile(file);
}

function addFileToList(fileName, url, usePassword = false, uploadOptions = null) {
    const fileItem = document.createElement('div');
    fileItem.className = 'file-item';

    // 检查是否设置了有效期
    const useExpiration = uploadOptions ? uploadOptions.expirationSeconds > 0 : document.getElementById('useExpiration')?.checked;

    // 添加下载警告（根据是否有有效期显示不同的消息）
    const warningText = document.createElement('div');
    warningText.style.color = '#ff6b35';
    warningText.style.fontSize = '12px';
    warningText.style.marginBottom = '5px';
    if (useExpiration) {
        const setExpirationBtn = document.getElementById('setExpirationBtn');
        const expirationSeconds = uploadOptions ? uploadOptions.expirationSeconds : setExpirationBtn.getAttribute('data-expiration-seconds');

        if (expirationSeconds) {
            // Convert seconds to human readable format
            const seconds = parseInt(expirationSeconds);
            let value = seconds;
            let unit = 'seconds';

            if (seconds % 86400 === 0) {
                value = seconds / 86400;
                unit = 'days';
            } else if (seconds % 3600 === 0) {
                value = seconds / 3600;
                unit = 'hours';
            } else if (seconds % 60 === 0) {
                value = seconds / 60;
                unit = 'minutes';
            }

            let expirationString = currentLang === 'zh'
                ? `${value}${unit}`
                : `${value} ${unit}`;

            warningText.innerHTML = currentLang === 'zh'
                ? `🕐 注意：此文件将在 ${expirationString} 后过期，期间可多次下载`
                : `🕐 Note: This file will expire after ${expirationString} and can be downloaded multiple times`;
        } else {
            // Default to 1 hour if no specific time was set
            let expirationString = currentLang === 'zh' ? '1小时' : '1 hour';
            warningText.innerHTML = currentLang === 'zh'
                ? `🕐 注意：此文件将在 ${expirationString} 后过期，期间可多次下载`
                : `🕐 Note: This file will expire after ${expirationString} and can be downloaded multiple times`;
        }
    } else {
        warningText.innerHTML = currentLang === 'zh'
            ? '⚠️ 注意：此链接只能使用一次，下载后文件将自动删除'
            : '⚠️ Note: This link can only be used once, file will be deleted after download';
    }

    // 添加密码保护警告
    let passwordWarning = null;
    if (usePassword) {
        passwordWarning = document.createElement('div');
        passwordWarning.style.color = '#e74c3c';
        passwordWarning.style.fontSize = '12px';
        passwordWarning.style.marginBottom = '5px';
        passwordWarning.innerHTML = currentLang === 'zh'
            ? '🔒 注意：此链接需要密码才能下载'
            : '🔒 Note: This link requires a password to download';
    }

    const fileUrl = document.createElement('span');
    fileUrl.className = 'file-url';
    const name = document.createElement('strong');
    name.textContent = `${fileName}:`;
    const link = document.createElement('a');
    link.href = url;
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    link.textContent = url;
    fileUrl.append(name, ' ', link);

    const copyButton = document.createElement('button');
    copyButton.className = 'copy-button';
    copyButton.textContent = currentLang === 'zh' ? '复制链接' : 'Copy URL';
    copyButton.onclick = function() {
        copyToClipboard(url);
        copyButton.textContent = currentLang === 'zh' ? '已复制！' : 'Copied!';
        setTimeout(() => {
            copyButton.textContent = currentLang === 'zh' ? '复制链接' : 'Copy URL';
        }, 2000);
    };

    fileItem.appendChild(warningText);
    if (passwordWarning) {
        fileItem.appendChild(passwordWarning);
    }
    fileItem.appendChild(fileUrl);
    fileItem.appendChild(copyButton);
    fileList.appendChild(fileItem);
}

async function uploadSimpleFile(file, maxRetries = 3) {
    const uploadingMsg = currentLang === 'zh'
        ? `正在上传 ${file.name}...`
        : `Uploading ${file.name}...`;
    showStatus(uploadingMsg, 'uploading');
    showProgress();

    let lastError;
    for (let attempt = 1; attempt <= maxRetries; attempt++) {
        try {
            const response = await uploadWithProgress(file, (progress) => {
                updateProgress(progress);
            });

            if (response.status === 200) {
                const responseUrl = response.responseText.trim();
                if (/^https?:\/\//i.test(responseUrl)) {
                    hideProgress();
                    // 根据是否设置了有效期显示不同的成功消息
                    const useExpiration = document.getElementById('useExpiration')?.checked;
                    let successMsg;
                    if (useExpiration) {
                        const setExpirationBtn = document.getElementById('setExpirationBtn');
                        const expirationSeconds = setExpirationBtn.getAttribute('data-expiration-seconds');

                        if (expirationSeconds) {
                            // Convert seconds to human readable format
                            const seconds = parseInt(expirationSeconds);
                            let value = seconds;
                            let unit = 'seconds';

                            if (seconds % 86400 === 0) {
                                value = seconds / 86400;
                                unit = 'days';
                            } else if (seconds % 3600 === 0) {
                                value = seconds / 3600;
                                unit = 'hours';
                            } else if (seconds % 60 === 0) {
                                value = seconds / 60;
                                unit = 'minutes';
                            }

                            let expirationString = currentLang === 'zh'
                                ? `${value}${unit}`
                                : `${value} ${unit}`;

                            successMsg = currentLang === 'zh'
                                ? `成功上传 ${file.name}！(有效期: ${expirationString})`
                                : `Successfully uploaded ${file.name}! (Expiration: ${expirationString})`;
                        } else {
                            successMsg = currentLang === 'zh'
                                ? `成功上传 ${file.name}！(默认有效期: 1小时)`
                                : `Successfully uploaded ${file.name}! (Default expiration: 1 hour)`;
                        }
                    } else {
                        successMsg = currentLang === 'zh'
                            ? `成功上传 ${file.name}！(一次性下载)`
                            : `Successfully uploaded ${file.name}! (One-time download)`;
                    }
                    showStatus(successMsg, 'success');
                    // 提取纯URL（去除警告信息）
                    const cleanUrl = responseUrl.split('\n')[0];
                    const usePassword = document.getElementById('usePassword')?.checked;
                    addFileToList(file.name, cleanUrl, usePassword);
                    uploadedFiles.push({ name: file.name, url: cleanUrl, passwordProtected: usePassword });
                    return;
                } else {
                    const errorMsg = currentLang === 'zh'
                        ? '上传完成但收到意外响应'
                        : 'Upload completed but received unexpected response';
                    throw new Error(errorMsg);
                }
            } else if (response.status === 401) {
                // Handle password error specifically
                hideProgress();
                const passwordErrorMsg = currentLang === 'zh'
                    ? '密码错误，请检查您输入的密码是否与服务器配置的PASSWORD环境变量相同'
                    : 'Password error, please check that the password you entered matches the PASSWORD environment variable configured on the server';
                showStatus(passwordErrorMsg, 'error');
                return;
            } else if (response.status === 429) {
                // 限流不重试，避免加剧限流
                hideProgress();
                const rateLimitMsg = currentLang === 'zh'
                    ? '上传过于频繁，请稍后再试'
                    : 'Too many uploads, please try again later';
                showStatus(rateLimitMsg, 'error');
                return;
            } else {
                throw new Error(`Server returned status ${response.status}`);
            }
        } catch (error) {
            lastError = error;
            console.log(`Upload failed (attempt ${attempt}/${maxRetries}):`, error);

            if (attempt < maxRetries) {
                const delay = Math.pow(2, attempt - 1) * 1000;
                console.log(`Retrying in ${delay/1000} seconds...`);
                const retryMsg = currentLang === 'zh'
                    ? `上传失败，${delay/1000} 秒后重试...`
                    : `Upload failed, retrying in ${delay/1000} seconds...`;
                showStatus(retryMsg, 'uploading');
                await new Promise(resolve => setTimeout(resolve, delay));
            }
        }
    }

    hideProgress();
    const failedMsg = currentLang === 'zh'
        ? `上传 ${file.name} 失败，已重试 ${maxRetries} 次。错误：${lastError.message}`
        : `Failed to upload ${file.name} after ${maxRetries} attempts. Error: ${lastError.message}`;
    showStatus(failedMsg, 'error');
}

function uploadWithProgress(file, onProgress) {
    return new Promise((resolve, reject) => {
        const xhr = new XMLHttpRequest();

        // Upload progress
        xhr.upload.addEventListener('progress', function(e) {
            if (e.lengthComputable) {
                const percentComplete = (e.loaded / e.total) * 100;
                onProgress(percentComplete);
            }
        });

        // Upload complete
        xhr.addEventListener('load', function() {
            resolve({
                status: xhr.status,
                responseText: xhr.responseText
            });
        });

        // Upload error
        xhr.addEventListener('error', function() {
            reject(new Error('Network error occurred'));
        });

        // Check if short URL option is selected
        const useShortUrl = document.getElementById('useShortUrl')?.checked;
        const uploadPath = useShortUrl ? `${UPLOAD_URL}/short` : `${UPLOAD_URL}/${file.name}`;

        // Check if password protection is enabled
        const usePassword = document.getElementById('usePassword')?.checked;
        const passwordInput = document.getElementById('passwordInput');

        // Check if expiration is set
        const useExpiration = document.getElementById('useExpiration')?.checked;

        // Make the request using PUT method to match curl -T behavior
        xhr.open('PUT', uploadPath);

        // Add Authorization header if password is provided
        if (usePassword && passwordInput.value) {
            xhr.setRequestHeader('Authorization', passwordInput.value);
        }

        // Add expiration header if expiration is set
        if (useExpiration) {
            const setExpirationBtn = document.getElementById('setExpirationBtn');
            let expirationSeconds = setExpirationBtn.getAttribute('data-expiration-seconds');

            // If no expiration time was explicitly set, use default (1 hour)
            if (!expirationSeconds) {
                // Default to 1 hour (3600 seconds)
                expirationSeconds = '3600';
            }

            xhr.setRequestHeader('X-Expiration-Seconds', expirationSeconds);
        }

        xhr.send(file);
    });
}

function copyToClipboard(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text);
    } else {
        // Fallback for older browsers
        const textArea = document.createElement('textarea');
        textArea.value = text;
        textArea.style.position = 'fixed';
        textArea.style.opacity = '0';
        document.body.appendChild(textArea);
        textArea.focus();
        textArea.select();
        document.execCommand('copy');
        document.body.removeChild(textArea);
    }
}
