/* Shared browser client for the Worker and Go resumable-upload APIs. */
(() => {
  const PART_SIZE = 8 * 1024 * 1024;
  const tasks = new Map();
  let database;
  const text = (en, zh) => currentLang === 'zh' ? zh : en;
  const hex = bytes => Array.from(bytes, value => value.toString(16).padStart(2, '0')).join('');
  const digest = async bytes => hex(new Uint8Array(await crypto.subtle.digest('SHA-256', bytes)));

  function openDatabase() {
    if (!database) {
      database = new Promise((resolve, reject) => {
        const request = indexedDB.open('bashupload-resumable', 1);
        request.onupgradeneeded = () => request.result.createObjectStore('uploads', { keyPath: 'key' });
        let blocked = false;
        request.onblocked = () => {
          blocked = true;
          reject(new Error('Upload storage blocked'));
        };
        request.onsuccess = () => blocked ? request.result.close() : resolve(request.result);
        request.onerror = () => reject(request.error);
      });
    }
    return database;
  }

  async function stored(method, value) {
    const db = await openDatabase();
    return new Promise((resolve, reject) => {
      const transaction = db.transaction('uploads', method === 'getAll' ? 'readonly' : 'readwrite');
      const request = transaction.objectStore('uploads')[method](value);
      transaction.oncomplete = () => resolve(request.result);
      transaction.onerror = () => reject(transaction.error);
      transaction.onabort = () => reject(transaction.error || new Error('Upload storage unavailable'));
    });
  }

  async function request(task, path, method = 'GET', body, hash) {
    const headers = { 'X-Upload-Token': task.record.token };
    const password = document.getElementById('passwordInput')?.value;
    if (password) headers.Authorization = password;
    if (hash) headers['X-Part-SHA256'] = hash;
    if (body && !hash) headers['Content-Type'] = 'application/json';
    // Abort also interrupts network waits and hashing between chunks.
    for (let attempt = 0; ; attempt++) {
      if (task.controller.signal.aborted) throw new DOMException('Paused', 'AbortError');
      try {
        const timeout = new AbortController();
        const abort = () => timeout.abort();
        task.controller.signal.addEventListener('abort', abort, { once: true });
        // Both completion and status recovery can wait for server-side deduplication.
        const timeoutMs = method === 'GET' || path.endsWith('/complete') ? 16 * 60 * 1000 : 90000;
        const timer = setTimeout(abort, timeoutMs);
        let response;
        try {
          response = await fetch(UPLOAD_URL + path, {
            method, headers, body: body && (hash ? body : JSON.stringify(body)), signal: timeout.signal,
          });
          const result = await response.json();
          if (response.ok) return result;
          const error = Object.assign(new Error(result.error || `HTTP ${response.status}`), { status: response.status });
          throw error;
        } finally {
          clearTimeout(timer);
          task.controller.signal.removeEventListener('abort', abort);
        }
      } catch (error) {
        if (task.controller.signal.aborted) throw new DOMException('Paused', 'AbortError');
        const retryable = !error.status || [408, 423, 429, 500, 502, 503, 504].includes(error.status);
        if (!retryable || attempt >= 5) throw error;
        task.status.textContent = text('Connection interrupted. Retrying…', '连接中断，正在重试…');
        await new Promise((resolve, reject) => {
          const abort = () => { clearTimeout(timer); reject(new DOMException('Paused', 'AbortError')); };
          const timer = setTimeout(() => {
            task.controller.signal.removeEventListener('abort', abort);
            resolve();
          }, error.status === 429 ? 60000 : Math.min(1000 * 2 ** attempt, 15000));
          task.controller.signal.addEventListener('abort', abort, { once: true });
        });
        if (!navigator.onLine) await new Promise((resolve, reject) => {
          task.status.textContent = text('Waiting for network…', '等待网络恢复…');
          const cleanup = () => {
            window.removeEventListener('online', online);
            task.controller.signal.removeEventListener('abort', abort);
          };
          const online = () => { cleanup(); resolve(); };
          const abort = () => { cleanup(); reject(new DOMException('Paused', 'AbortError')); };
          window.addEventListener('online', online, { once: true });
          task.controller.signal.addEventListener('abort', abort, { once: true });
        });
      }
    }
  }

  function render(record) {
    const container = document.getElementById('resumableUploads');
    const row = document.createElement('div');
    row.className = 'resumable-upload';
    const name = document.createElement('strong');
    name.textContent = record.name;
    const status = document.createElement('div');
    status.setAttribute('role', 'status');
    status.textContent = text('Select the original file to continue.', '重新选择原文件以继续上传。');
    const progress = document.createElement('progress');
    progress.max = record.size;
    progress.value = 0;
    progress.setAttribute('aria-label', record.name);
    const controls = document.createElement('div');
    controls.className = 'resumable-controls';
    const resume = document.createElement('button');
    resume.type = 'button';
    resume.textContent = text('Continue upload', '继续上传');
    const pause = document.createElement('button');
    pause.type = 'button';
    pause.textContent = text('Pause', '暂停');
    pause.hidden = true;
    const cancel = document.createElement('button');
    cancel.type = 'button';
    cancel.textContent = text('Cancel upload', '取消上传');
    const picker = document.createElement('input');
    picker.type = 'file';
    picker.hidden = true;
    controls.append(resume, pause, cancel, picker);
    row.append(name, status, progress, controls);
    container.append(row);
    const task = { record, row, status, progress, resume, pause, cancel, controller: new AbortController(), running: false };
    resume.onclick = () => task.file ? run(task) : picker.click();
    picker.onchange = () => {
      const file = picker.files[0];
      if (file) { task.file = file; run(task); }
      picker.value = '';
    };
    pause.onclick = () => task.controller.abort();
    cancel.onclick = async () => {
      task.controller.abort();
      if (task.promise) await task.promise;
      task.controller = new AbortController();
      cancel.disabled = true;
      resume.disabled = true;
      try {
        const id = task.record.id || await digest(new TextEncoder().encode(task.record.token));
        try { await request(task, '/api/uploads/' + id, 'DELETE'); }
        catch (error) { if (![404, 410].includes(error.status)) throw error; }
        await stored('delete', task.record.key);
        tasks.delete(task.record.key);
        row.remove();
      } catch (error) {
        status.textContent = error.message;
      } finally {
        cancel.disabled = false;
        resume.disabled = false;
      }
    };
    tasks.set(record.key, task);
    return task;
  }

  async function fingerprint(task) {
    const hashes = [];
    const file = task.file;
    if (file.size !== task.record.size || file.name !== task.record.name) {
      task.file = null;
      throw new Error(text('Choose the original file with the same name and size.', '请选择同名、同大小的原文件。'));
    }
    for (let offset = 0; offset < file.size; offset += PART_SIZE) {
      if (task.controller.signal.aborted) throw new DOMException('Paused', 'AbortError');
      hashes.push(await digest(await file.slice(offset, offset + PART_SIZE).arrayBuffer()));
      task.status.textContent = text('Verifying file', '正在校验文件') + ` ${Math.round(Math.min(offset + PART_SIZE, file.size) / file.size * 100)}%`;
    }
    return { hashes, fingerprint: await digest(new TextEncoder().encode(hashes.join(''))) };
  }

  function run(task) {
    if (task.running) return task.promise;
    task.running = true;
    task.controller = new AbortController();
    task.resume.hidden = true;
    task.pause.hidden = false;
    task.promise = transfer(task).catch(error => {
      task.status.textContent = error.name === 'AbortError'
        ? text('Paused. Continue here or reselect this file after reopening the page.', '已暂停。可继续上传，或重新打开页面后选择此文件。')
        : error.message;
      if ([404, 410].includes(error.status)) {
        task.status.textContent += text(' Cancel this task and select the file again.', ' 请取消此任务，再重新选择文件上传。');
      }
    }).finally(() => {
      task.running = false;
      task.resume.hidden = false;
      task.pause.hidden = true;
    });
    return task.promise;
  }

  async function transfer(task) {
    const record = task.record;
    const verified = await fingerprint(task);
    if (record.fingerprint && record.fingerprint !== verified.fingerprint) {
      task.file = null;
      throw new Error(text('File content differs. Select the original file.', '文件内容不同，请重新选择原文件。'));
    }
    if (task.controller.signal.aborted) throw new DOMException('Paused', 'AbortError');
    // Only fall back before a new session could have reached the server.
    if (!record.fingerprint) {
      record.fingerprint = verified.fingerprint;
      try {
        await stored('put', record);
      } catch (error) {
        delete record.fingerprint;
        if (task.controller.signal.aborted) throw new DOMException('Paused', 'AbortError');
        console.warn('Cannot save upload, using simple upload', error);
        tasks.delete(record.key);
        task.row.remove();
        return uploadSimpleFile(task.file);
      }
    }
    let session;
    if (record.id) {
      session = await request(task, '/api/uploads/' + record.id);
    } else {
      session = await request(task, '/api/uploads', 'POST', {
        name: record.name, size: record.size, type: record.type,
        expirationSeconds: record.expirationSeconds, short: record.short,
        fingerprint: record.fingerprint,
      });
      record.id = session.id;
      // The persisted token also makes creation idempotent on reload.
      await stored('put', record).catch(error => console.warn('Cannot update upload ID', error));
    }
    if (session.state === 'cancelled' || session.state === 'aborting') {
      throw new Error(text('This upload was cancelled. Cancel the local task and upload again.', '此上传已取消，请移除此任务后重新上传。'));
    }
    if (session.partSize !== PART_SIZE || session.size !== record.size) throw new Error('Upload configuration mismatch / 上传配置不匹配');
    const parts = new Map(session.parts.map(part => [part.number, part]));
    let confirmed = 0;
    for (const [number, part] of parts) {
      if (verified.hashes[number - 1] !== part.sha256) throw new Error('File content differs / 文件内容不同');
      confirmed += part.size;
    }
    task.progress.value = confirmed;
    if (session.state !== 'completed') {
      for (let index = 0; index < verified.hashes.length; index++) {
        if (parts.has(index + 1)) continue;
        const chunk = task.file.slice(index * PART_SIZE, (index + 1) * PART_SIZE);
        task.status.textContent = text('Uploading', '正在上传') + ` ${Math.floor(confirmed / record.size * 100)}%`;
        session = await request(task, `/api/uploads/${record.id}/parts/${index + 1}`, 'PUT', chunk, verified.hashes[index]);
        confirmed += chunk.size;
        task.progress.value = confirmed;
      }
      task.status.textContent = text('Finishing upload…', '正在完成上传…');
      session = await request(task, `/api/uploads/${record.id}/complete`, 'POST');
    }
    if (!/^https?:\/\//.test(session.url || '')) throw new Error('Invalid download URL / 下载链接无效');
    record.expirationSeconds = session.expirationSeconds;
    addFileToList(record.name, session.url, record.passwordProtected, record);
    uploadedFiles.push({ name: record.name, url: session.url, passwordProtected: record.passwordProtected });
    await stored('delete', record.key).catch(error => console.warn('Cannot remove completed upload', error));
    tasks.delete(record.key);
    task.row.remove();
  }

  const ready = (async () => {
    try {
      if (!window.indexedDB || !window.crypto?.subtle) return false;
      for (const record of await stored('getAll')) render(record);
      return true;
    } catch (error) {
      console.warn('Resumable upload storage unavailable', error);
      return false;
    }
  })();

  window.startResumableUpload = async file => {
    if (!await ready) return uploadSimpleFile(file);
    const key = JSON.stringify([file.name, file.size, file.lastModified]);
    let task = tasks.get(key);
    if (!task) {
      const expirationSeconds = document.getElementById('useExpiration')?.checked
        ? Number(document.getElementById('setExpirationBtn').getAttribute('data-expiration-seconds') || 3600) : 0;
      const record = {
        key, name: file.name, size: file.size, type: file.type || 'application/octet-stream',
        token: hex(crypto.getRandomValues(new Uint8Array(32))), expirationSeconds,
        short: Boolean(document.getElementById('useShortUrl')?.checked),
        passwordProtected: Boolean(serverConfig?.needPassword || document.getElementById('usePassword')?.checked),
      };
      task = render(record);
    }
    if (task.running) return task.promise;
    task.file = file;
    return run(task);
  };
})();
