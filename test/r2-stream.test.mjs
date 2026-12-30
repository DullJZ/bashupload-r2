import test from 'node:test';
import assert from 'node:assert/strict';
import { putR2Stream } from '../src/r2-stream.js';

function source(chunks) {
  return new ReadableStream({
    pull(controller) {
      if (!chunks.length) controller.close();
      else {
        const chunk = chunks.shift();
        if (chunk instanceof Error) controller.error(chunk);
        else controller.enqueue(chunk);
      }
    },
  });
}
function bucket() {
  const result = { parts: [], aborted: false, completed: false };
  result.put = async (key, bytes) => { result.body = bytes; return { size: bytes.length }; };
  result.createMultipartUpload = async () => ({
    uploadPart: async (number, bytes) => { result.parts.push(bytes.slice()); return { partNumber: number, etag: String(number) }; },
    complete: async () => { result.completed = true; return { size: result.parts.reduce((size, bytes) => size + bytes.length, 0) }; },
    abort: async () => { result.aborted = true; },
  });
  return result;
}

test('unknown-length bodies preserve bytes across arbitrary stream chunks', async () => {
  const storage = bucket();
  const input = new Uint8Array(8 * 1024 * 1024 + 9).fill(42);
  const output = await putR2Stream(storage, 'file', source([input.subarray(0, 3), input.subarray(3)]), {}, null);
  assert.equal(output.size, input.length);
  assert.equal(storage.parts.length, 2);
  assert.deepEqual(storage.parts[1], new Uint8Array(9).fill(42));
  assert.equal(storage.completed, true);
});

test('unknown-length small/empty bodies use put and oversized interrupted streams abort multipart', async () => {
  const small = bucket();
  await putR2Stream(small, 'file', source([new Uint8Array([1, 2])]), {}, null);
  assert.deepEqual(small.body, new Uint8Array([1, 2]));
  const empty = bucket();
  assert.equal((await putR2Stream(empty, 'empty', null, {}, null)).size, 0);
  const broken = bucket();
  await assert.rejects(putR2Stream(broken, 'file', source([new Uint8Array(8 * 1024 * 1024), new Error('size limit')]), {}, null), /size limit/);
  assert.equal(broken.aborted, true);
  assert.equal(broken.completed, false);
});
