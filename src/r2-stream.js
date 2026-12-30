// R2 put() requires a known-length stream. Preserve streaming for ordinary
// requests and use bounded multipart chunks when Content-Length is absent.
export async function putR2Stream(bucket, key, stream, options, contentLength) {
  if (!stream) return bucket.put(key, new Uint8Array(0), options);
  if (Number.isSafeInteger(contentLength) && contentLength >= 0) {
    const fixed = new FixedLengthStream(contentLength);
    const controller = new AbortController();
    const pump = stream.pipeTo(fixed.writable, { signal: controller.signal });
    try {
      const [result] = await Promise.all([bucket.put(key, fixed.readable, options), pump]);
      return result;
    } finally {
      controller.abort();
    }
  }

  const partSize = 8 * 1024 * 1024;
  const reader = stream.getReader();
  let buffer = new Uint8Array(partSize);
  let used = 0;
  let upload;
  const parts = [];
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      let offset = 0;
      while (offset < value.byteLength) {
        const count = Math.min(partSize - used, value.byteLength - offset);
        buffer.set(value.subarray(offset, offset + count), used);
        used += count;
        offset += count;
        if (used === partSize) {
          upload ||= await bucket.createMultipartUpload(key, options);
          parts.push(await upload.uploadPart(parts.length + 1, buffer));
          buffer = new Uint8Array(partSize);
          used = 0;
        }
      }
    }
    if (!upload) return await bucket.put(key, buffer.subarray(0, used), options);
    if (used) parts.push(await upload.uploadPart(parts.length + 1, buffer.subarray(0, used)));
    return await upload.complete(parts);
  } catch (error) {
    if (upload) {
      try { await upload.abort(); }
      catch (abortError) { console.error('Multipart cleanup failed', abortError); }
    }
    throw error;
  } finally {
    await reader.cancel();
  }
}
