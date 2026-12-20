import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { goto } from '$app/navigation';
import { api } from './api.js';
import { login, logout, isAuthenticated } from './stores/authStore.svelte.js';

vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('$app/paths', () => ({ resolve: (p) => p }));

function jsonResponse({
	status = 200,
	ok = true,
	statusText = 'OK',
	body = null,
	contentType = 'application/json',
	contentLength = null
} = {}) {
	return {
		status,
		ok,
		statusText,
		headers: {
			get: (name) => {
				if (name.toLowerCase() === 'content-type') return contentType;
				if (name.toLowerCase() === 'content-length') return contentLength;
				return null;
			}
		},
		json: async () => body
	};
}

describe('api', () => {
	let fetchMock;

	beforeEach(() => {
		fetchMock = vi.fn();
		vi.stubGlobal('fetch', fetchMock);
		vi.spyOn(console, 'error').mockImplementation(() => {});
		logout();
		api._supportedMimeTypesCache = null;
		goto.mockClear();
	});

	afterEach(() => {
		vi.unstubAllGlobals();
		vi.restoreAllMocks();
	});

	it('injects the Bearer header when a token is set', async () => {
		login('tok-1', { username: 'admin', role: 'admin' });
		fetchMock.mockResolvedValue(jsonResponse({ body: [] }));
		await api.documents.list();
		const [url, opts] = fetchMock.mock.calls[0];
		expect(url).toBe('/api/v1/documents?limit=50&offset=0&sort_by=created_at&sort_order=desc');
		expect(opts.headers.Authorization).toBe('Bearer tok-1');
	});

	it('omits the Authorization header without a token', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ body: [] }));
		await api.documents.list();
		expect(fetchMock.mock.calls[0][1].headers?.Authorization).toBeUndefined();
	});

	it('logs out and redirects on 401, returning null', async () => {
		login('tok-1', { username: 'admin', role: 'admin' });
		fetchMock.mockResolvedValue(jsonResponse({ status: 401, ok: false }));
		expect(await api.documents.get(1)).toBeNull();
		expect(isAuthenticated()).toBe(false);
		expect(goto).toHaveBeenCalledWith('login');
	});

	it('returns null on non-ok responses', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ status: 500, ok: false, statusText: 'Boom' }));
		expect(await api.documents.get(1)).toBeNull();
	});

	it('returns null for 204 and zero-length responses', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ status: 204, ok: true }));
		expect(await api.documents.get(1)).toBeNull();

		fetchMock.mockResolvedValue(jsonResponse({ body: null, contentLength: '0' }));
		expect(await api.documents.get(1)).toBeNull();
	});

	it('returns null when fetch rejects', async () => {
		fetchMock.mockRejectedValue(new Error('network down'));
		expect(await api.documents.get(1)).toBeNull();
	});

	it('requestRaw exposes ok, status and parsed data', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ body: { accepted: 2 } }));
		expect(await api.consume.upload([new File(['x'], 'a.pdf')])).toEqual({
			ok: true,
			status: 200,
			data: { accepted: 2 }
		});
	});

	it('requestRaw keeps data null for non-JSON payloads and network errors', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ body: 'plain', contentType: 'text/plain' }));
		expect(await api.consume.upload([new File(['x'], 'a.pdf')])).toEqual({
			ok: true,
			status: 200,
			data: null
		});

		fetchMock.mockRejectedValue(new Error('network down'));
		expect(await api.consume.upload([new File(['x'], 'a.pdf')])).toEqual({
			ok: false,
			status: 0,
			data: null
		});
	});

	it('supportedMimeTypes caches the result across calls', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ body: [{ extension: '.pdf' }] }));
		await api.supportedMimeTypes();
		await api.supportedMimeTypes();
		expect(fetchMock).toHaveBeenCalledTimes(1);
		expect(await api.supportedMimeTypes()).toEqual([{ extension: '.pdf' }]);
	});

	it('batches.resume posts to the resume endpoint, adding retry_failed only when asked', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ body: { resumed: true } }));

		await api.batches.resume('b-1', true);
		expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/batches/b-1/resume?retry_failed=true');
		expect(fetchMock.mock.calls[0][1].method).toBe('POST');

		await api.batches.resume('b-2');
		expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/batches/b-2/resume');
	});

	it('batches.list sends task_status only when a filter is set', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ body: { batches: [] } }));

		await api.batches.list('failed', 10, 0);
		expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/batches?task_status=failed&limit=10&offset=0');

		await api.batches.list();
		expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/batches?limit=20&offset=0');
	});

	it('documents.regenerateThumbnail posts to the thumbnail endpoint', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ body: { batch_id: 'b-1' } }));

		const result = await api.documents.regenerateThumbnail('d-1');
		expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/documents/d-1/thumbnail');
		expect(fetchMock.mock.calls[0][1].method).toBe('POST');
		expect(result).toEqual({ ok: true, status: 200, data: { batch_id: 'b-1' } });
	});

	it('duplicates.list shapes the envelope with the scan block and threshold', async () => {
		fetchMock.mockResolvedValue(
			jsonResponse({
				body: {
					results: [{ id: 1 }],
					total: 7,
					scan: { state: 'idle', batch_id: '', last_completed_at: null },
					threshold: 0.5
				}
			})
		);

		const data = await api.duplicates.list({
			q: 'report',
			min_score: 0.7,
			exact_only: 1,
			limit: 25,
			offset: 0
		});

		const params = new URLSearchParams(fetchMock.mock.calls[0][0].split('?')[1]);
		expect(params.get('q')).toBe('report');
		expect(params.get('min_score')).toBe('0.7');
		expect(params.get('exact_only')).toBe('1');
		expect(params.get('limit')).toBe('25');
		expect(params.get('offset')).toBe('0');
		expect(data.results).toHaveLength(1);
		expect(data.total).toBe(7);
		expect(data.scan.state).toBe('idle');
		expect(data.threshold).toBe(0.5);
	});

	it('duplicates.list drops empty filters and returns null on failure', async () => {
		fetchMock.mockResolvedValue(jsonResponse({ body: { results: [], total: 0 } }));
		const data = await api.duplicates.list({ q: '', min_score: undefined, limit: 50 });
		const params = new URLSearchParams(fetchMock.mock.calls[0][0].split('?')[1]);
		expect(params.get('q')).toBeNull();
		expect(params.get('min_score')).toBeNull();
		expect(params.get('limit')).toBe('50');
		expect(data).toEqual({ results: [], total: 0, scan: null, threshold: null });

		fetchMock.mockResolvedValue(jsonResponse({ status: 500, ok: false, body: null }));
		expect(await api.duplicates.list()).toBeNull();
	});
});
