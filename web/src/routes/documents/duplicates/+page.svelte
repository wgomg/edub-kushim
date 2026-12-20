<script>
	import { onMount } from 'svelte';
	import { api } from '#lib/api.js';
	import { confirmStore } from '#lib/stores/confirmStore.svelte.js';
	import { toastStore } from '#lib/stores/toastStore.svelte.js';
	import * as authStore from '#lib/stores/authStore.svelte.js';
	import { resolve } from '$app/paths';

	const PAGE_SIZE = 25;

	let pairs = $state([]);
	let total = $state(0);
	let loading = $state(true);
	let scanning = $state(false);
	let busy = $state('');
	let q = $state('');
	let minScore = $state('');
	let appliedQ = $state('');
	let appliedMinScore = $state('');
	let page = $state(1);

	let clusters = $derived.by(() => {
		const groups = [];
		for (const pair of pairs) {
			let group = groups.find((g) => g.cluster === pair.cluster);
			if (!group) {
				group = { cluster: pair.cluster, items: [] };
				groups.push(group);
			}
			group.items.push(pair);
		}
		return groups;
	});

	let pageCount = $derived(Math.max(1, Math.ceil(total / PAGE_SIZE)));

	onMount(() => {
		load();
	});

	async function load() {
		loading = true;
		const data = await api.duplicates.list({
			q: appliedQ,
			min_score: appliedMinScore,
			limit: PAGE_SIZE,
			offset: (page - 1) * PAGE_SIZE
		});
		const lastPage = Math.max(1, Math.ceil(data.total / PAGE_SIZE));
		if (page > lastPage) {
			page = lastPage;
			return load();
		}
		pairs = data.results;
		total = data.total;
		loading = false;
	}

	function applyFilters(event) {
		event.preventDefault();
		appliedQ = q.trim();
		appliedMinScore = minScore;
		page = 1;
		load();
	}

	function setPage(next) {
		page = next;
		load();
	}

	function score(value) {
		return `${(Number(value) * 100).toFixed(0)}%`;
	}

	function authorScore(value) {
		return value === null || value === undefined ? '—' : score(value);
	}

	async function runScan() {
		const ok = await confirmStore.confirm({
			title: 'Run duplicate scan',
			message: 'Queue a full-corpus duplicate scan now? A sweep is a whole-library pass.'
		});
		if (!ok) return;
		scanning = true;
		const res = await api.duplicates.scan();
		scanning = false;
		if (res?.ok || res?.status === 202) {
			toastStore.success('Duplicate scan queued');
		} else if (res?.status === 409) {
			toastStore.error('A duplicate scan is already queued');
		} else {
			toastStore.error('Scan failed — try again');
		}
	}

	async function decide(pair, action) {
		let title = 'Dismiss pair';
		let message =
			'Mark this pair as not a duplicate? It stays dismissed while both documents’ text is unchanged.';
		let danger = false;
		if (action === 'keep_a' || action === 'keep_b') {
			const loser =
				action === 'keep_a' ? pair.doc_b_title || 'Untitled' : pair.doc_a_title || 'Untitled';
			title = 'Keep this document';
			message = `Keep the other document and move “${loser}” to the trash?`;
			danger = true;
		}
		const ok = await confirmStore.confirm({ title, message, danger });
		if (!ok) return;
		busy = `${pair.id}:${action}`;
		const res = await api.duplicates.decide(pair.doc_a_id, pair.doc_b_id, action);
		busy = '';
		if (res?.ok) {
			toastStore.success(
				action === 'not_duplicate'
					? 'Pair dismissed'
					: 'Decision recorded — the other document was moved to the trash'
			);
			await load();
		} else {
			toastStore.error(res?.data?.error ?? `Decision failed (${res?.status ?? 0})`);
		}
	}
</script>

{#if !authStore.authResolved()}
	<p class="text-parchment-500">Loading…</p>
{:else if authStore.authEnabled() && !authStore.isEditor()}
	<p class="text-parchment-500">You do not have permission to view this page.</p>
{:else}
	<div class="space-y-4">
		<div class="flex flex-wrap items-center justify-between gap-3">
			<div>
				<h1 class="text-2xl font-semibold text-parchment-200">Possible Duplicates</h1>
				<p class="mt-1 text-sm text-parchment-500">
					Content-similar document pairs awaiting review. Nothing is deleted until you decide.
				</p>
			</div>
			<button
				onclick={runScan}
				disabled={scanning}
				class="rounded-lg bg-gold-500 px-4 py-2 text-sm font-medium text-clay-950 hover:bg-gold-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:ring-offset-2 focus-visible:ring-offset-clay-950 disabled:opacity-50"
			>
				{scanning ? 'Queueing…' : 'Scan Now'}
			</button>
		</div>

		<form class="flex flex-wrap items-end gap-2" onsubmit={applyFilters}>
			<label class="flex flex-col gap-1 text-xs text-parchment-500">
				Title
				<input
					type="search"
					bind:value={q}
					placeholder="Filter by title…"
					class="w-56 rounded-lg border border-clay-800 bg-clay-900 px-3 py-1.5 text-sm text-parchment-200 placeholder-parchment-600 focus:border-gold-500 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
				/>
			</label>
			<label class="flex flex-col gap-1 text-xs text-parchment-500">
				Minimum similarity
				<select
					bind:value={minScore}
					class="rounded-lg border border-clay-800 bg-clay-900 px-3 py-1.5 text-sm text-parchment-200 focus:border-gold-500 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
				>
					<option value="">Any</option>
					<option value="0.5">50%</option>
					<option value="0.6">60%</option>
					<option value="0.7">70%</option>
					<option value="0.8">80%</option>
					<option value="0.9">90%</option>
				</select>
			</label>
			<button
				type="submit"
				class="rounded-lg border border-clay-800 px-3 py-2 text-sm font-medium text-parchment-400 hover:bg-clay-800 hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
			>
				Apply
			</button>
		</form>

		{#if loading}
			<p class="text-parchment-500">Loading…</p>
		{:else if total === 0}
			<div class="rounded-lg border border-clay-800 p-8 text-center">
				<p class="text-parchment-500">No open duplicate pairs.</p>
				<p class="mt-1 text-xs text-parchment-600">
					Run a scan to compare the library’s enriched documents.
				</p>
			</div>
		{:else}
			<div class="space-y-4">
				{#each clusters as group (group.cluster)}
					<section class="overflow-x-auto rounded-lg border border-clay-800">
						<header
							class="flex items-center justify-between border-b border-clay-800 bg-clay-900 px-4 py-2"
						>
							<span class="font-mono text-xs font-semibold tracking-wide text-parchment-400">
								Cluster {group.cluster}
							</span>
							<span class="text-xs text-parchment-500">
								{group.items.length} pair{group.items.length === 1 ? '' : 's'}
							</span>
						</header>
						<table class="w-full text-left text-sm">
							<thead>
								<tr class="border-b border-clay-800 bg-clay-900">
									<th class="px-4 py-2 font-medium text-parchment-400">Document A</th>
									<th class="px-4 py-2 font-medium text-parchment-400">Document B</th>
									<th class="px-4 py-2 font-medium text-parchment-400">Signals</th>
									<th class="px-4 py-2 font-medium text-parchment-400">Actions</th>
								</tr>
							</thead>
							<tbody>
								{#each group.items as pair (pair.id)}
									<tr
										class="border-b border-clay-800 align-top last:border-b-0 hover:bg-clay-900/50"
									>
										<td class="px-4 py-3">
											<a
												href={resolve(`documents/${pair.doc_a_uuid}`)}
												class="font-medium text-parchment-200 hover:text-gold-500 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
												>{pair.doc_a_title || 'Untitled'}</a
											>
											<div class="mt-0.5 text-xs text-parchment-500">
												{pair.doc_a_char_count.toLocaleString()} chars
											</div>
										</td>
										<td class="px-4 py-3">
											<a
												href={resolve(`documents/${pair.doc_b_uuid}`)}
												class="font-medium text-parchment-200 hover:text-gold-500 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
												>{pair.doc_b_title || 'Untitled'}</a
											>
											<div class="mt-0.5 text-xs text-parchment-500">
												{pair.doc_b_char_count.toLocaleString()} chars
											</div>
										</td>
										<td class="px-4 py-3 text-xs text-parchment-400">
											<div>
												<strong class="font-medium text-parchment-200">
													{score(pair.jaccard)} similar text
												</strong>
												· {score(pair.containment)} contains
											</div>
											<div class="mt-0.5">
												title {score(pair.title_jaccard)} · authors {authorScore(
													pair.author_jaccard
												)}
											</div>
											{#if pair.same_md5 || pair.same_sha512 || pair.same_text_hash}
												<div class="mt-1 flex flex-wrap gap-1">
													{#if pair.same_md5 || pair.same_sha512}
														<span
															class="rounded-full border border-lapis-300/35 bg-lapis-300/10 px-1.5 py-0.5 text-[10px] text-lapis-300"
															>identical file</span
														>
													{/if}
													{#if pair.same_text_hash}
														<span
															class="rounded-full border border-gold-500/35 bg-gold-500/10 px-1.5 py-0.5 text-[10px] text-gold-500"
															>identical text</span
														>
													{/if}
												</div>
											{/if}
										</td>
										<td class="px-4 py-3">
											<div class="flex flex-wrap gap-1.5">
												<button
													onclick={() => decide(pair, 'keep_a')}
													disabled={busy !== ''}
													class="rounded-md border border-clay-800 px-2 py-1 text-xs font-medium text-parchment-300 hover:bg-clay-800 hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-50"
												>
													Keep A
												</button>
												<button
													onclick={() => decide(pair, 'keep_b')}
													disabled={busy !== ''}
													class="rounded-md border border-clay-800 px-2 py-1 text-xs font-medium text-parchment-300 hover:bg-clay-800 hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-50"
												>
													Keep B
												</button>
												<button
													onclick={() => decide(pair, 'not_duplicate')}
													disabled={busy !== ''}
													class="rounded-md border border-clay-800 px-2 py-1 text-xs font-medium text-parchment-400 hover:bg-clay-800 hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-50"
												>
													Not a duplicate
												</button>
											</div>
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</section>
				{/each}

				<div class="flex items-center justify-between text-xs text-parchment-500">
					<span>
						Showing {(page - 1) * PAGE_SIZE + 1}–{Math.min(page * PAGE_SIZE, total)} of {total}
					</span>
					<div class="flex gap-2">
						<button
							disabled={page <= 1}
							onclick={() => setPage(page - 1)}
							class="rounded-md border border-clay-800 px-2 py-1 text-parchment-400 hover:bg-clay-800 hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40"
						>
							Previous
						</button>
						<button
							disabled={page >= pageCount}
							onclick={() => setPage(page + 1)}
							class="rounded-md border border-clay-800 px-2 py-1 text-parchment-400 hover:bg-clay-800 hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40"
						>
							Next
						</button>
					</div>
				</div>
			</div>
		{/if}
	</div>
{/if}
