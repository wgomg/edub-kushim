<script>
	import { onDestroy, untrack } from 'svelte';
	import { api } from '#lib/api.js';
	import { createListQuery, listWindow } from '#lib/list/listQuery.svelte.js';
	import Icon from '#lib/components/Icon.svelte';
	import Modal from '#lib/components/Modal.svelte';
	import SlideOver from '#lib/components/SlideOver.svelte';
	import FoldTagModal from '#lib/components/tags/FoldTagModal.svelte';
	import ProvisionalFilters from '#lib/components/tags/ProvisionalFilters.svelte';
	import SplitTagModal from '#lib/components/tags/SplitTagModal.svelte';
	import TagDefinitionPanel from '#lib/components/tags/TagDefinitionPanel.svelte';
	import TagDocumentsPanel from '#lib/components/tags/TagDocumentsPanel.svelte';
	import TagReviewHelp from '#lib/components/tags/TagReviewHelp.svelte';
	import { confirmStore } from '#lib/stores/confirmStore.svelte.js';
	import { toastStore } from '#lib/stores/toastStore.svelte.js';
	import { documentsLabel, formatDate, formatDateTime, formatNumber } from '#lib/utils/html.js';
	import { pairRelationLabel, pairRelations } from '#lib/utils/tagIdentity.js';
	import { demotionLabel } from '#lib/utils/tagReconcile.js';
	import { criteria, provisionalQuery, reviewStates } from './provisionalQuery.js';

	// defer records the judge's abstention, not a content criterion: the verdict badge already says when
	// it fired, so the rubric counts only the five substantive checks
	const rubricCriteria = criteria.filter((c) => c.key !== 'defer');

	// the demotion triggers a restore may clear: rule-driven revocations the current rules re-derive
	// mass decay and operator demotions are standing decisions, not verdicts, and are not restorable
	const verdictDemotionReasons = new Set([
		'single_signal',
		'judge_defer',
		'corroborated_failures',
		'person_facet',
		'person_review',
		'deterministic_only',
		'no_dimension',
		'part_rejected'
	]);

	const cardClass =
		'grid grid-cols-1 gap-2 rounded-lg border border-clay-800 bg-clay-900 p-3.5 md:grid-cols-[minmax(0,1fr)_16rem] md:gap-x-3 md:pl-4';
	const contentClass = 'order-1 flex min-w-0 flex-col gap-1.5 md:col-start-1 md:row-start-1';
	const sideClass =
		'contents md:col-start-2 md:row-start-1 md:flex md:flex-col md:gap-1 md:self-start md:border-l md:border-clay-800 md:pl-3';
	const decisionsClass =
		'order-2 grid grid-cols-2 gap-1.5 border-t border-clay-800 pt-2 md:order-none md:border-t-0 md:pt-0';
	const sideSeparatorClass = 'my-1.5 hidden h-px bg-clay-800 md:block';
	const utilitiesClass = 'order-4 flex flex-wrap gap-x-2.5 gap-y-0.5 md:order-none';
	const resolveClass =
		'order-3 flex flex-wrap items-center gap-1.5 border-t border-clay-800 pt-2 md:col-span-2 md:order-none';
	const resolveLabelClass =
		'shrink-0 text-[0.59375rem] font-semibold tracking-[0.09em] text-parchment-600 uppercase';

	const criteriaPill = 'rounded-full px-2 py-0.5 font-mono text-[0.6875rem] whitespace-nowrap';
	const pillBase =
		'rounded-full px-2 py-0.5 font-mono text-[0.6875rem] font-medium whitespace-nowrap';
	const pillPlain = `${pillBase} bg-clay-800 text-parchment-400`;
	const pillOk = `${pillBase} bg-emerald-600/20 text-emerald-500`;
	const pillWarn = `${pillBase} bg-amber-600/20 text-amber-400`;
	const pillButton =
		'cursor-pointer hover:brightness-125 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const summaryPill = `${criteriaPill} bg-clay-800 text-parchment-500`;

	const btnApprove =
		'inline-flex w-full items-center justify-center gap-1.5 rounded-md bg-gold-500 px-2 py-1 text-xs font-medium text-clay-950 hover:bg-gold-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const btnReject =
		'inline-flex w-full items-center justify-center gap-1.5 rounded-md px-2 py-1 text-xs text-parchment-400 hover:bg-terracotta-900/40 hover:text-terracotta-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const btnAction =
		'inline-flex max-w-full items-center gap-1.5 rounded-md border border-clay-700 px-2.5 py-1 text-xs font-medium text-parchment-300 hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const btnUtil =
		'inline-flex items-center gap-1 rounded px-0 py-0.5 text-[0.6875rem] text-parchment-500 hover:text-parchment-200 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const btnHelp =
		'inline-flex items-center gap-1.5 rounded-lg border border-clay-700 px-2.5 py-1 text-xs font-medium text-parchment-300 hover:border-gold-500 hover:text-gold-400 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const sortClass =
		'px-2 py-1 text-[0.6875rem] focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const sortActive = 'bg-gold-500 font-semibold text-clay-950';
	const sortIdle = 'bg-clay-900 text-parchment-500 hover:bg-clay-800 hover:text-parchment-200';

	const btnGhost =
		'rounded-lg px-3 py-1.5 text-xs text-parchment-400 hover:bg-clay-800 hover:text-terracotta-500 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-50';
	const countLink =
		'flex items-center gap-1.5 text-xs text-parchment-400 tabular-nums underline-offset-[3px] hover:text-lapis-300 hover:underline hover:decoration-lapis-300/40 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const pagerButton =
		'rounded-md border border-clay-700 px-2.5 py-1 text-parchment-400 hover:border-gold-500 hover:text-gold-500 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-40';
	const inputClass =
		'w-full rounded-md border border-clay-700 bg-clay-900 px-3 py-1.5 text-sm text-parchment-200 placeholder-parchment-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none';
	const btnPrimary =
		'rounded-lg bg-gold-500 px-3 py-1.5 text-xs font-medium text-clay-950 hover:bg-gold-600 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none disabled:opacity-50';

	let { onchanged = null } = $props();

	let acting = $state(null);
	let identityActing = $state(false);
	let facetsOpen = $state(false);
	let facets = $state(null);
	let stateValues = $state(null);

	let helpOpen = $state(false);
	let helpSection = $state('overview');
	let defineOpen = $state(false);
	let defineTerm = $state('');
	let docsOpen = $state(false);
	let docsTag = $state('');
	let renaming = $state(null);
	let renameName = $state('');
	let renameError = $state('');
	let renamingBusy = $state(false);
	let splitting = $state(null);
	let splitParts = $state([]);
	let folding = $state(null);

	async function fetchProvisional({ limit, offset, query, signal }) {
		const result = await api.tags.provisionalList(limit, offset, {
			criteria: query.criteria,
			states: query.states,
			q: query.q,
			sort: query.sort,
			signal
		});
		if (!result.ok) throw new Error('Failed to load new tags.');
		return {
			items: result.data?.results ?? [],
			total: result.data?.total ?? 0,
			pendingTotal: result.data?.pending_identity_total ?? 0,
			stateValues: result.data?.state_values ?? null
		};
	}

	const provisional = createListQuery({
		fetcher: fetchProvisional,
		codec: provisionalQuery,
		keyField: 'id'
	});

	const tags = $derived(provisional.rows);
	const total = $derived(provisional.total ?? 0);
	const loading = $derived(provisional.loading);
	const error = $derived(provisional.error);
	const pendingTotal = $derived(provisional.data?.pendingTotal ?? 0);
	const query = $derived(provisional.query.q);
	const filterStates = $derived(
		Object.fromEntries(provisional.query.criteria.map((entry) => [entry.key, entry.state]))
	);
	const stateFilter = $derived(provisional.query.states);
	const provSort = $derived(provisional.query.sort);
	const pager = $derived(
		listWindow({
			page: provisional.query.page,
			pageSize: provisional.query.pageSize,
			rowCount: tags.length,
			total
		})
	);

	$effect(() => {
		const values = provisional.data?.stateValues;
		if (Array.isArray(values) && values.length > 0) stateValues = values;
	});

	// the counts ride a dedicated endpoint so opening the menu never re-runs the list chain; the effect
	// keeps them as fresh as the list data they complement, and a closed menu stops requesting
	let facetsController = null;

	async function loadFacets() {
		facetsController?.abort();
		facetsController = new AbortController();
		try {
			const result = await api.tags.provisionalCounts({
				q: provisional.query.q,
				criteria: provisional.query.criteria,
				states: provisional.query.states,
				facets: true,
				signal: facetsController.signal
			});
			if (result.ok) facets = result.data?.state_facets ?? null;
		} catch (err) {
			if (err?.name === 'AbortError') return;
		}
	}

	$effect(() => {
		if (facetsOpen && provisional.data) untrack(() => loadFacets());
	});

	let hasFilters = $derived(
		query !== '' || criteria.some((c) => filterStates[c.key]) || stateFilter.length > 0
	);

	// the server owns the canonical state values; the local list only supplies the labels and the menu
	// grouping
	let activeReviewStates = $derived(
		stateValues ? reviewStates.filter((s) => stateValues.includes(s.value)) : reviewStates
	);

	function criteriaArray(states) {
		return criteria.filter((c) => states[c.key]).map((c) => ({ key: c.key, state: states[c.key] }));
	}

	// one load runs the list query, its count and the per-row identity lookups, so keystrokes wait for a
	// pause instead of firing a full query set per character; the draft updates immediately so a
	// criterion toggle or a clear always commits what the user currently sees

	// this list cannot use QueryDraft: the input lives inside ProvisionalFilters' `q` prop instead of a
	// local input, so there is no focus signal here; a pending commit is tracked explicitly, and an
	// external q write while it is pending cancels the commit and applies the URL
	let draftQuery = $state(provisional.query.q);
	let lastCommitted = provisional.query.q;
	let scheduledQuery = null;
	let queryTimer;
	$effect(() => {
		const committed = provisional.query.q;
		if (committed === lastCommitted) return;
		lastCommitted = committed;
		if (committed === draftQuery) {
			scheduledQuery = null;
			return;
		}
		if (scheduledQuery != null && committed !== scheduledQuery) clearTimeout(queryTimer);
		scheduledQuery = null;
		draftQuery = committed;
	});
	function onQueryChange(value) {
		draftQuery = value;
		scheduledQuery = value;
		clearTimeout(queryTimer);
		queryTimer = setTimeout(() => {
			scheduledQuery = null;
			provisional.update({ q: value });
		}, 300);
	}
	onDestroy(() => {
		clearTimeout(queryTimer);
		facetsController?.abort();
	});

	// the menu shows what each state would add; the effect above fetches those counts from the dedicated
	// endpoint without touching the list, and closing the menu aborts any request still running
	function onFacetsRequested() {
		facetsOpen = true;
	}

	function onFacetsClosed() {
		facetsOpen = false;
		facetsController?.abort();
	}

	function applyFilters(next) {
		clearTimeout(queryTimer);
		scheduledQuery = next.q;
		draftQuery = next.q;
		provisional.update({
			q: next.q,
			criteria: criteriaArray(next.criteria),
			states: [...next.states]
		});
	}

	function clearFilters() {
		applyFilters({ q: '', criteria: {}, states: [] });
	}

	function prevPage() {
		if (provisional.query.page === 0) return;
		provisional.update({ page: provisional.query.page - 1 });
	}

	function nextPage() {
		if (!pager.hasMore) return;
		provisional.update({ page: provisional.query.page + 1 });
	}

	function setSort(value) {
		if (provSort === value) return;
		provisional.update({ sort: value });
	}

	function openHelp(section) {
		helpSection = section;
		helpOpen = true;
	}

	function openDefinition(name) {
		defineTerm = name;
		defineOpen = true;
	}

	function openDocuments(name) {
		docsTag = name;
		docsOpen = true;
	}

	async function approve(tag) {
		acting = tag.id;
		const result = await api.tags.promote(tag.id);
		acting = null;
		if (result.ok) {
			toastStore.success(`Approved "${tag.name}"`);
			if (onchanged) onchanged();
		} else if (result.status !== 409) {
			toastStore.error('Failed to approve tag');
		}
		provisional.reload();
	}

	async function reject(tag) {
		const ok = await confirmStore.confirm({
			title: 'Reject tag',
			message: `Reject tag "${tag.name}"? It is deleted and blocked from enrichment.`,
			danger: true
		});
		if (!ok) return;
		acting = tag.id;
		const result = await api.tags.delete(tag.id);
		acting = null;
		if (result.ok) {
			toastStore.success(`Rejected "${tag.name}"`);
			if (onchanged) onchanged();
		} else {
			toastStore.error('Failed to reject tag');
		}
		provisional.reload();
	}

	async function retire(tag) {
		const ok = await confirmStore.confirm({
			title: 'Retire tag',
			message: `Retire "${tag.name}"? The tag is removed now and its ${documentsLabel(tag.document_count)} lose the assignment. The name is not blocked, so enrichment may propose it again.`,
			danger: true
		});
		if (!ok) return;
		acting = tag.id;
		const result = await api.tags.retire(tag.id);
		acting = null;
		if (result.ok) {
			toastStore.success(`Retired "${tag.name}"`);
			if (onchanged) onchanged();
		} else {
			toastStore.error('Failed to retire tag');
		}
		provisional.reload();
	}

	async function accept(tag) {
		const ok = await confirmStore.confirm({
			title: 'Accept as provisional',
			message: `Accept "${tag.name}" as provisional? The deferral is cleared; the value waits for the promotion floor and promotes once enough live documents carry it.`
		});
		if (!ok) return;
		acting = tag.id;
		const result = await api.tags.accept(tag.id);
		acting = null;
		if (result.ok) {
			toastStore.success(`Accepted "${tag.name}" as provisional`);
			if (onchanged) onchanged();
		} else if (result.status === 409) {
			toastStore.error(result.data?.error ?? 'The tag cannot be accepted');
		} else {
			toastStore.error('Failed to accept the tag');
		}
		provisional.reload();
	}

	async function keepDemoted(tag) {
		const ok = await confirmStore.confirm({
			title: 'Keep demoted',
			message: `Keep "${tag.name}" demoted? The floor-recovery prompt is withdrawn; the value stays demoted and out of the automatic promotion worklist until an operator acts on it again.`
		});
		if (!ok) return;
		acting = tag.id;
		const result = await api.tags.keepDemoted(tag.id);
		acting = null;
		if (result.ok) {
			toastStore.success(`Kept "${tag.name}" demoted`);
			if (onchanged) onchanged();
		} else if (result.status === 409) {
			toastStore.error(result.data?.error ?? 'The recovery cannot be dismissed');
		} else {
			toastStore.error('Failed to keep the tag demoted');
		}
		provisional.reload();
	}

	async function restore(tag) {
		const ok = await confirmStore.confirm({
			title: 'Restore to provisional',
			message: `Restore "${tag.name}" to provisional? The demotion is cleared and the value is re-judged by the current rules; it promotes if they admit it at the floor.`
		});
		if (!ok) return;
		acting = tag.id;
		const result = await api.tags.restore(tag.id);
		acting = null;
		if (result.ok) {
			toastStore.success(`Restored "${tag.name}" to provisional`);
			if (onchanged) onchanged();
		} else if (result.status === 409) {
			toastStore.error(result.data?.error ?? 'The tag cannot be restored');
		} else {
			toastStore.error('Failed to restore the tag');
		}
		provisional.reload();
	}

	async function foldInto(tag) {
		const anchor = tag.identity_hold;
		const ok = await confirmStore.confirm({
			title: 'Fold into the existing value',
			message: `Fold "${tag.name}" into "${anchor}"? Its ${documentsLabel(tag.document_count)} move onto "${anchor}", and "${tag.name}" stops existing as a tag.`,
			danger: true
		});
		if (!ok) return;
		acting = tag.id;
		const result = await api.tags.fold(tag.name, anchor);
		acting = null;
		if (result.ok) {
			toastStore.success(`Folded "${tag.name}" into "${anchor}"`);
			if (onchanged) onchanged();
		} else if (result.status === 409) {
			toastStore.error(result.data?.error ?? 'Fold did not apply — the target may already be gone');
		} else {
			toastStore.error('Failed to fold tag');
		}
		provisional.reload();
	}

	async function makeCanonical(tag) {
		const anchor = tag.identity_hold;
		const ok = await confirmStore.confirm({
			title: 'Make this tag canonical',
			message: `Fold "${anchor}" into "${tag.name}"? "${anchor}" loses its row and standing, its documents move onto "${tag.name}", and "${tag.name}" stays provisional until approved.`,
			danger: true
		});
		if (!ok) return;
		acting = tag.id;
		const result = await api.tags.fold(anchor, tag.name);
		acting = null;
		if (result.ok) {
			toastStore.success(`Folded "${anchor}" into "${tag.name}"`);
			if (onchanged) onchanged();
		} else if (result.status === 409) {
			toastStore.error(result.data?.error ?? 'Fold did not apply — the target may already be gone');
		} else {
			toastStore.error('Failed to fold tag');
		}
		provisional.reload();
	}

	async function keepSeparate(tag) {
		const anchor = tag.identity_hold;
		const ok = await confirmStore.confirm({
			title: 'Keep the values separate',
			message: `Keep "${tag.name}" separate from "${anchor}"? The identity hold clears; the value keeps standing on its own and follows the ordinary review and promotion rules.`
		});
		if (!ok) return;
		acting = tag.id;
		const result = await api.tags.separate(tag.id);
		acting = null;
		if (result.ok) {
			toastStore.success(`Kept "${tag.name}" separate from "${anchor}"`);
			if (onchanged) onchanged();
		} else if (result.status === 409) {
			toastStore.error(result.data?.error ?? 'The hold is already gone');
		} else {
			toastStore.error('Failed to keep the values separate');
		}
		provisional.reload();
	}

	async function keepWhole(tag) {
		const ok = await confirmStore.confirm({
			title: 'Keep the compound whole',
			message: `Keep "${tag.name}" whole? The hold is cleared and the value stays as it is.`
		});
		if (!ok) return;
		await submitComposition(tag, 'keep', []);
	}

	async function applyParts(tag) {
		const parts = tag.composition_parts ?? [];
		const ok = await confirmStore.confirm({
			title: 'Apply the parts alongside',
			message: `Apply ${parts.length} part(s) alongside "${tag.name}"? No documents move; the parts are attached to the same documents.`
		});
		if (!ok) return;
		await submitComposition(tag, 'keep', parts);
	}

	async function submitComposition(tag, disposition, parts) {
		acting = tag.id;
		const result = await api.tags.compositionDecision(tag.id, disposition, parts);
		acting = null;
		if (result.ok) {
			if (disposition === 'split') toastStore.success(`Split "${tag.name}"`);
			else if (parts.length > 0) toastStore.success(`Applied the parts alongside "${tag.name}"`);
			else toastStore.success(`Kept "${tag.name}" whole`);
			if (onchanged) onchanged();
		} else if (result.status === 409) {
			toastStore.error('Tag is no longer provisional');
		} else {
			toastStore.error('Failed to apply the decision');
		}
		provisional.reload();
	}

	function openSplit(tag) {
		splitting = tag;
		splitParts = tag.composition_parts ?? [];
	}

	function openRename(tag) {
		renaming = tag;
		renameName = tag.name;
		renameError = '';
	}

	async function submitRename() {
		if (!renaming) return;
		const name = renameName.trim();
		if (!name) {
			renameError = 'Tag name is required';
			return;
		}
		renamingBusy = true;
		const tag = renaming;
		const result = await api.tags.update(tag.id, name);
		renamingBusy = false;
		if (result.ok) {
			toastStore.success(`Renamed "${tag.name}"`);
			renaming = null;
			if (onchanged) onchanged();
			provisional.reload();
		} else if (result.status === 409) {
			renameError = 'Tag already exists';
		} else {
			renameError = 'Failed to rename the tag';
		}
	}

	async function judgeNow(tag) {
		await enqueueRejudge(tag, 'quality');
	}

	async function rejudgeComposition(tag) {
		await enqueueRejudge(tag, 'composition');
	}

	async function enqueueRejudge(tag, scope) {
		acting = tag.id;
		const result = await api.tags.rejudge(tag.id, scope);
		acting = null;
		if (result.ok) {
			toastStore.success(rejudgeMessage(scope));
		} else if (result.status === 409) {
			toastStore.error(result.data?.error ?? 'Nothing to re-judge');
		} else {
			toastStore.error('Failed to queue the re-judge');
		}
		provisional.reload();
	}

	function rejudgeMessage(scope) {
		return scope === 'composition' ? 'Re-judge queued' : 'Quality judge queued';
	}

	async function reevaluateIdentity() {
		identityActing = true;
		const result = await api.tags.reevaluateIdentity();
		identityActing = false;
		if (result.ok) {
			toastStore.success('Identity adjudication queued');
		} else {
			toastStore.error('Failed to queue identity adjudication');
		}
		provisional.reload();
	}

	const PERSON_CLASS_LABELS = {
		not_person: 'not person',
		real_individual: 'real individual',
		mythological_or_legendary: 'myth/legend',
		fictional: 'fictional',
		uncertain: 'uncertain'
	};

	function criterionMark(value) {
		if (value === true) return '✓';
		if (value === false) return '✗';
		return '—';
	}

	function criterionDisplay(c, value) {
		return c.key === 'person_class' ? (PERSON_CLASS_LABELS[value] ?? '—') : criterionMark(value);
	}

	function criterionPassed(c, value) {
		return c.key === 'person_class' ? value === 'not_person' : value === true;
	}

	function criterionClass(c, value) {
		if (c.key === 'person_class') {
			if (value === 'not_person') return 'bg-emerald-600/20 text-emerald-500';
			if (value === 'real_individual') return 'bg-clay-800 text-terracotta-500';
			return 'bg-amber-600/20 text-amber-400';
		}
		if (value === true) return 'bg-emerald-600/20 text-emerald-500';
		if (value === false) return 'bg-clay-800 text-terracotta-500';
		return 'bg-clay-800 text-parchment-600';
	}

	function criterionAnswered(value) {
		return value !== undefined && value !== null;
	}

	function passingCount(tag) {
		return rubricCriteria.filter(
			(c) =>
				criterionAnswered(tag.verdict.criteria?.[c.key]) &&
				criterionPassed(c, tag.verdict.criteria?.[c.key])
		).length;
	}

	function answeredCount(tag) {
		return rubricCriteria.filter((c) => criterionAnswered(tag.verdict.criteria?.[c.key])).length;
	}

	function failingCriteria(tag) {
		return rubricCriteria.filter((c) => !criterionPassed(c, tag.verdict.criteria?.[c.key]));
	}

	function criterionReason(tag, value) {
		if (criterionAnswered(value)) return '';
		if (tag.verdict.criteria?.defer === true) return 'deferred';
		if (tag.verdict.criteria?.composition_keep === true) return 'composition keep';
		return '';
	}

	function criterionText(tag, c) {
		const value = tag.verdict.criteria?.[c.key];
		const reason = criterionReason(tag, value);
		return `${c.label} ${criterionDisplay(c, value)}${reason ? ` (${reason})` : ''}`;
	}

	function rubricSummary(tag) {
		const passed = passingCount(tag);
		const answered = answeredCount(tag);
		const deferred = tag.verdict.criteria?.defer === true;
		const mark = !deferred && passed === answered ? ' ✓' : '';
		const suffix = deferred ? ' · deferred' : '';
		return `rubric ${passed}/${answered}${mark}${suffix}`;
	}

	function rubricTitle(tag) {
		const detail = rubricCriteria
			.map((c) => `${c.label} ${criterionDisplay(c, tag.verdict.criteria?.[c.key])}`)
			.join(', ');
		const defer = tag.verdict.criteria?.defer;
		const deferDetail =
			defer === true ? 'defer: abstained' : defer === false ? 'defer: did not abstain' : 'defer: —';
		return [verdictMeta(tag), detail, deferDetail].filter(Boolean).join(' · ');
	}

	function verdictPillClass(tag) {
		if (!tag.verdict) return pillPlain;
		if (isAccepted(tag)) return pillOk;
		return tag.verdict.pass ? pillOk : pillWarn;
	}

	function isAccepted(tag) {
		return !!tag.accepted_at;
	}

	function isBareDeferral(tag) {
		return (
			!!tag.verdict &&
			verdictOutcome(tag) === 'defer' &&
			!isAccepted(tag) &&
			!tag.identity_hold &&
			!tag.composition_action &&
			!tag.demoted_at
		);
	}

	function verdictOutcome(tag) {
		if (tag.verdict.outcome) return tag.verdict.outcome;
		if (tag.verdict.pass) return 'admit';
		return tag.verdict.criteria?.defer === true ? 'defer' : 'reject';
	}

	function verdictLabel(tag) {
		if (!tag.verdict) return 'no verdict';
		if (isAccepted(tag)) return 'accepted — awaiting promotion floor';
		if (tag.verdict.pass) return 'awaiting promotion floor';
		return verdictOutcome(tag) === 'defer' ? 'deferred to review' : 'judge rejected';
	}

	function verdictTitle(tag) {
		if (!tag.verdict) return 'Never judged — no verdict was recorded when this tag was born';
		if (isAccepted(tag))
			return tag.criteria_disagreement
				? `An operator accepted this value; the current criteria disagree (${tag.criteria_disagreement}) but the operator decision stands`
				: 'An operator accepted this deferral; the value now waits for the promotion floor';
		if (tag.verdict.pass) return 'The quality judge admitted this tag';
		if (verdictOutcome(tag) === 'defer') return 'The quality judge deferred this tag to review';
		return 'The quality judge rejected this tag';
	}

	function verdictMeta(tag) {
		return [tag.verdict.model, formatDateTime(tag.verdict.verdict_at)].filter(Boolean).join(' · ');
	}

	function foldClassLabel(foldClass) {
		switch (foldClass) {
			case 'relational_adjective':
				return 'relational adjective';
			case 'inflection':
				return 'inflection';
			case 'derivation':
				return 'derivation';
			case 'none':
				return 'no fold class';
			default:
				return '';
		}
	}

	function pairPill(tag) {
		const partner = tag.identity_pair_partner;
		const relation = tag.identity_pair_relation;
		const canonical = tag.identity_pair_canonical;
		const label = pairRelationLabel(relation);
		if (relation === pairRelations.sameConcept && !canonical) {
			return {
				tone: pillWarn,
				label: `fold deferred → ${partner}`,
				title:
					'The pair judge found one concept but could not name the canonical, so both values stay live; fold one into the other with Fold into… to resolve the pair'
			};
		}
		if (relation === pairRelations.sameConcept) {
			const title =
				canonical === tag.name
					? `The pair judge folded “${partner}” into this name: the same concept, with this label as the canonical`
					: `The pair judge named “${canonical}” as the canonical of this same-concept pair with “${partner}”`;
			return { tone: pillPlain, label: `${label} → ${partner}`, title };
		}
		const reason =
			relation === pairRelations.nearSynonym
				? 'closely related but not substitutable'
				: relation === pairRelations.distinct
					? 'the two name different concepts'
					: 'the judge recorded this relation';
		return {
			tone: pillPlain,
			label: `${label} → ${partner}`,
			title: `The pair judge kept this value separate from “${partner}”: ${reason} (${label})`
		};
	}
</script>

<div class="mb-4 flex flex-wrap items-center gap-x-3 gap-y-2">
	<h2 class="text-base font-semibold text-parchment-200">Provisional queue</h2>
	{#if !loading && !error}
		<span class="text-[0.8125rem] text-parchment-500">
			{formatNumber(total)} awaiting review{#if hasFilters}
				· filtered{/if}
		</span>
	{/if}
	<div class="ml-auto flex items-center gap-2">
		<div
			class="flex overflow-hidden rounded-md border border-clay-700"
			role="group"
			aria-label="Queue order"
		>
			<button
				type="button"
				class="{sortClass} {provSort === 'newest' ? sortActive : sortIdle}"
				aria-pressed={provSort === 'newest'}
				onclick={() => setSort('newest')}
			>
				Newest
			</button>
			<button
				type="button"
				class="{sortClass} {provSort === 'oldest' ? sortActive : sortIdle}"
				aria-pressed={provSort === 'oldest'}
				onclick={() => setSort('oldest')}
			>
				Oldest
			</button>
		</div>
		{#if pendingTotal > 0}
			<button
				onclick={reevaluateIdentity}
				disabled={identityActing}
				class={btnGhost}
				title="Adjudicate the pending identity evidence now instead of waiting for the daily identity pass"
			>
				{identityActing ? 'Queueing…' : 'Reevaluate identity'}
			</button>
		{/if}
		<button
			type="button"
			class={btnHelp}
			title="Open the tag review guide"
			onclick={() => openHelp('overview')}
		>
			<Icon name="help" size={14} />
			Help
		</button>
	</div>
</div>

<ProvisionalFilters
	q={draftQuery}
	{criteria}
	criteriaStates={filterStates}
	reviewStates={activeReviewStates}
	states={stateFilter}
	{facets}
	onquerychange={onQueryChange}
	onchange={applyFilters}
	onfacets={onFacetsRequested}
	onfacetsclose={onFacetsClosed}
/>

<p class="mb-4 max-w-3xl text-[0.8125rem] text-parchment-500">
	New tags stay provisional until the admission decision admits them and enough live documents carry
	them to clear the promotion floor. Approve promotes a tag into the shared vocabulary; reject
	deletes it and blocks it from enrichment.
	<button
		type="button"
		class="underline underline-offset-[3px] hover:text-parchment-300"
		onclick={() => openHelp('overview')}>How this queue works</button
	>.
</p>

{#if loading}
	<p class="text-[0.8125rem] text-parchment-500">Loading new tags…</p>
{:else if error}
	<p class="text-[0.8125rem] text-terracotta-500" role="alert">{error}</p>
{:else if tags.length === 0}
	<div
		class="rounded-lg border border-dashed border-clay-800 px-4 py-12 text-center text-parchment-500"
	>
		{#if hasFilters}
			<p>
				No tags match the current filters.
				<button
					onclick={clearFilters}
					class="underline underline-offset-[3px] hover:text-parchment-300"
				>
					Clear filters
				</button>
			</p>
		{:else}
			<p>
				<span
					class="mr-1.5 inline-block h-[0.45rem] w-[0.45rem] rounded-full bg-emerald-400"
					aria-hidden="true"
				></span>
				<b class="font-semibold text-parchment-300">Queue is clear.</b>
				No provisional tags. New tags appear here once enrichment assigns them to a document.
			</p>
		{/if}
	</div>
{:else}
	<ul class="flex flex-col gap-2">
		{#each tags as tag (tag.id)}
			<li class={cardClass}>
				<div class={contentClass}>
					<div class="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
						<button
							type="button"
							class="inline-flex items-center gap-1.5 text-left text-[0.9375rem] font-semibold text-parchment-200 underline-offset-[3px] hover:text-lapis-300 hover:underline hover:decoration-lapis-300/40 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
							title="Look up this term"
							onclick={() => openDefinition(tag.name)}
						>
							<Icon name="search" size={13} class="shrink-0 text-lapis-400" />
							{tag.name}
						</button>
						<button
							type="button"
							class={countLink}
							title="Show the documents carrying this tag"
							onclick={() => openDocuments(tag.name)}
						>
							<Icon name="file-text" size={12} class="text-lapis-400" />
							{documentsLabel(tag.document_count)}
						</button>
						<span class="text-xs text-parchment-500">
							· created {formatDate(tag.created_at)}
						</span>
					</div>

					<div class="flex flex-wrap items-center gap-1.5">
						<button
							type="button"
							class="{verdictPillClass(tag)} {pillButton}"
							title={verdictTitle(tag)}
							onclick={() => openHelp('verdict')}>{verdictLabel(tag)}</button
						>
						{#if tag.criteria_disagreement}
							<button
								type="button"
								class="{pillWarn} {pillButton}"
								title="The current criteria no longer admit this value; the operator acceptance stands until reviewed"
								onclick={() => openHelp('accepted')}
								>current criteria: {tag.criteria_disagreement}</button
							>
						{/if}
						{#if tag.pending_identity > 0}
							<button
								type="button"
								class="{pillWarn} {pillButton}"
								title="This tag is waiting for a same-intent decision; the daily identity pass resolves it, or trigger the reevaluation"
								onclick={() => openHelp('identity-pending')}>identity pending</button
							>
						{/if}
						{#if tag.identity_hold}
							{@const foldClass = foldClassLabel(tag.identity_fold_class)}
							<button
								type="button"
								class="{pillWarn} {pillButton}"
								title="The identity judge refused a fold of this tag onto that store value; promotion waits for review{foldClass
									? ` · fold class: ${foldClass}`
									: ''}"
								onclick={() => openHelp('identity-hold')}
								>identity hold → {tag.identity_hold}{foldClass ? ` · ${foldClass}` : ''}</button
							>
						{/if}
						{#if tag.identity_pair_relation}
							{@const pair = pairPill(tag)}
							<button
								type="button"
								class="{pair.tone} {pillButton}"
								title={pair.title}
								onclick={() => openHelp('identity-pair')}>{pair.label}</button
							>
						{/if}
						{#if tag.composition_hold}
							<button
								type="button"
								class="{pillWarn} {pillButton}"
								title="The split decision could not settle this compound; promotion waits for review"
								onclick={() => openHelp('split-hold')}>split hold → {tag.composition_hold}</button
							>
						{/if}
						{#if tag.composition_reason === 'judge_unavailable' && !tag.composition_hold}
							<button
								type="button"
								class="{pillPlain} {pillButton}"
								title="No split judge was available; the compound was kept whole and is re-judged when emitted again"
								onclick={() => openHelp('composition-degraded')}
								>composition → judge_unavailable</button
							>
						{/if}
						{#if tag.demoted_at}
							<button
								type="button"
								class="{pillWarn} {pillButton}"
								title="This tag's standing was revoked; restore it to re-judge under the current rules, or approve to promote it directly"
								onclick={() => openHelp('demoted')}
								>demoted → {demotionLabel(tag.demoted_reason)}</button
							>
						{/if}
						{#if tag.floor_reached}
							<button
								type="button"
								class="{pillOk} {pillButton}"
								title="Live documents reached the recurrence floor while the verdict still defers; accept it to promote at the floor, or keep it demoted"
								onclick={() => openHelp('floor-reached')}>floor reached</button
							>
						{/if}
					</div>

					{#if tag.verdict?.criteria}
						<div class="flex flex-wrap items-center gap-1.5" title={rubricTitle(tag)}>
							{#each failingCriteria(tag) as c (c.key)}
								<span class="{criteriaPill} {criterionClass(c, tag.verdict.criteria?.[c.key])}">
									{criterionText(tag, c)}
								</span>
							{/each}
							<span class={summaryPill}>{rubricSummary(tag)}</span>
						</div>
					{/if}
				</div>

				<div class={sideClass}>
					<div class={decisionsClass}>
						<button
							type="button"
							class={btnApprove}
							title="Approve — promote into the shared vocabulary"
							disabled={acting === tag.id}
							onclick={() => approve(tag)}
						>
							<Icon name="check" size={14} />
							Approve
						</button>
						<button
							type="button"
							class={btnReject}
							title="Reject — delete and block the name"
							disabled={acting === tag.id}
							onclick={() => reject(tag)}
						>
							<Icon name="close" size={14} />
							Reject
						</button>
					</div>
					<div class={sideSeparatorClass}></div>
					<div class={utilitiesClass}>
						{#if !tag.verdict}
							<button
								type="button"
								class={btnUtil}
								title="Judge this tag now"
								disabled={acting === tag.id}
								onclick={() => judgeNow(tag)}
							>
								<Icon name="judge-now" size={13} />
								Judge now
							</button>
						{/if}
						<button
							type="button"
							class={btnUtil}
							title="Fold this tag into another tag; its documents move there and this name becomes an alias"
							disabled={acting === tag.id}
							onclick={() => (folding = tag)}
						>
							<Icon name="fold" size={13} />
							Fold into…
						</button>
						<button
							type="button"
							class={btnUtil}
							title="Split this tag into components you choose; the components are created, the documents move onto them, and this tag is deleted"
							disabled={acting === tag.id}
							onclick={() => openSplit(tag)}
						>
							<Icon name="split" size={13} />
							Split…
						</button>
						{#if tag.demoted_at && verdictDemotionReasons.has(tag.demoted_reason)}
							<button
								type="button"
								class={btnUtil}
								title="Clear this rule-driven demotion and re-judge the value under the current rules"
								disabled={acting === tag.id}
								onclick={() => restore(tag)}
							>
								<Icon name="restore" size={13} />
								Restore
							</button>
						{/if}
						<button
							type="button"
							class={btnUtil}
							title="Rename this tag"
							disabled={acting === tag.id}
							onclick={() => openRename(tag)}
						>
							<Icon name="edit" size={13} />
							Rename
						</button>
					</div>
				</div>

				<div class={resolveClass}>
					<span class={resolveLabelClass}>Resolve</span>
					{#if isBareDeferral(tag) || tag.floor_reached}
						<button
							type="button"
							class={btnAction}
							title="Clear the deferral: the value waits for the promotion floor like any admitted tag"
							disabled={acting === tag.id}
							onclick={() => accept(tag)}
						>
							<Icon name="circle-check" size={13} />
							Accept as provisional
						</button>
					{/if}
					{#if tag.floor_reached}
						<button
							type="button"
							class={btnAction}
							title="Withdraw the floor-recovery prompt: the value stays demoted and leaves the automatic promotion worklist"
							disabled={acting === tag.id}
							onclick={() => keepDemoted(tag)}
						>
							<Icon name="demote" size={13} />
							Keep demoted
						</button>
					{/if}
					{#if tag.identity_hold}
						<button
							type="button"
							class={btnAction}
							title="Fold this tag into “{tag.identity_hold}”: its documents move there and this name becomes an alias"
							disabled={acting === tag.id}
							onclick={() => foldInto(tag)}
						>
							<Icon name="fold" size={13} />
							Fold into “{tag.identity_hold}”
						</button>
						<button
							type="button"
							class={btnAction}
							title="Fold “{tag.identity_hold}” into this tag: this name becomes canonical"
							disabled={acting === tag.id}
							onclick={() => makeCanonical(tag)}
						>
							<Icon name="make-canonical" size={13} />
							Make canonical
						</button>
						<button
							type="button"
							class={btnAction}
							title="Keep this tag separate from “{tag.identity_hold}”: the hold clears and the value stands on its own"
							disabled={acting === tag.id}
							onclick={() => keepSeparate(tag)}
						>
							<Icon name="keep-separate" size={13} />
							Keep separate
						</button>
					{/if}
					{#if tag.composition_action === 'undecided'}
						<button
							type="button"
							class={btnAction}
							title="Split the compound into its components…"
							disabled={acting === tag.id}
							onclick={() => openSplit(tag)}
						>
							<Icon name="split" size={13} />
							Split now…
						</button>
						<button
							type="button"
							class={btnAction}
							title="Record that the compound is a value in its own right"
							disabled={acting === tag.id}
							onclick={() => keepWhole(tag)}
						>
							<Icon name="keep-whole" size={13} />
							Keep whole
						</button>
					{/if}
					{#if tag.composition_action === 'keep'}
						{#if (tag.composition_parts ?? []).length > 0}
							<button
								type="button"
								class={btnAction}
								title="Apply the parts alongside the compound"
								disabled={acting === tag.id}
								onclick={() => applyParts(tag)}
							>
								<Icon name="apply-parts" size={13} />
								Apply parts alongside
							</button>
						{/if}
						<button
							type="button"
							class={btnAction}
							title="Record that the compound is a value in its own right"
							disabled={acting === tag.id}
							onclick={() => keepWhole(tag)}
						>
							<Icon name="keep-whole" size={13} />
							Keep whole
						</button>
					{/if}
					{#if tag.composition_action === 'degraded'}
						<button
							type="button"
							class={btnAction}
							title="Queue a fresh composition judgment"
							disabled={acting === tag.id}
							onclick={() => rejudgeComposition(tag)}
						>
							<Icon name="retry" size={13} />
							Re-judge
						</button>
					{/if}
					<button
						type="button"
						class={btnAction}
						title="Retire — remove the tag without blocking the name"
						disabled={acting === tag.id}
						onclick={() => retire(tag)}
					>
						<Icon name="retire" size={13} />
						Retire
					</button>
				</div>
			</li>
		{/each}
	</ul>
	{#if total > 0}
		<div class="flex flex-wrap items-center justify-between gap-3 pt-1 text-sm">
			<p class="text-parchment-500">
				Showing {pager.rangeStart}–{pager.rangeEnd} of {total}
			</p>
			<div class="flex items-center gap-3">
				<button disabled={provisional.query.page === 0} onclick={prevPage} class={pagerButton}
					>Prev</button
				>
				<button disabled={!pager.hasMore} onclick={nextPage} class={pagerButton}> Next </button>
			</div>
		</div>
	{/if}
{/if}

<SlideOver open={helpOpen} title="Tag review guide" onClose={() => (helpOpen = false)}>
	<TagReviewHelp section={helpSection} />
</SlideOver>

<SlideOver open={defineOpen} title="Tag definition" onClose={() => (defineOpen = false)}>
	<TagDefinitionPanel term={defineTerm} />
</SlideOver>

<SlideOver open={docsOpen} title="Tag documents" onClose={() => (docsOpen = false)}>
	{#key docsTag}
		<TagDocumentsPanel tag={docsTag} />
	{/key}
</SlideOver>

<Modal
	open={renaming !== null}
	title="Rename tag"
	onClose={() => {
		renaming = null;
		renamingBusy = false;
	}}
>
	<form
		onsubmit={(e) => {
			e.preventDefault();
			submitRename();
		}}
	>
		<div class="space-y-4">
			<div>
				<label for="rename-tag" class="mb-1 block text-xs font-medium text-parchment-400"
					>Name</label
				>
				<input
					id="rename-tag"
					name="rename-tag"
					type="text"
					bind:value={renameName}
					autocomplete="off"
					class={inputClass}
				/>
				<p class="mt-1.5 text-[0.75rem] text-parchment-600">
					The verdict and hold journals are keyed by name, so the tag shows no verdict until it is
					judged again under the new name.
				</p>
			</div>
			{#if renameError}
				<p class="text-sm text-terracotta-500" aria-live="polite">{renameError}</p>
			{/if}
			<div class="flex justify-end gap-2">
				<button
					type="button"
					onclick={() => (renaming = null)}
					class="rounded-md px-3 py-1.5 text-xs font-medium text-parchment-400 hover:bg-clay-800 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
				>
					Cancel
				</button>
				<button type="submit" disabled={renamingBusy} class={btnPrimary}>
					{renamingBusy ? 'Saving…' : 'Save'}
				</button>
			</div>
		</div>
	</form>
</Modal>

<FoldTagModal
	open={folding !== null}
	tag={folding}
	onClose={() => (folding = null)}
	onfolded={() => {
		if (onchanged) onchanged();
		provisional.reload();
	}}
/>

<SplitTagModal
	open={splitting !== null}
	tag={splitting}
	initialParts={splitParts}
	onClose={() => (splitting = null)}
	onsplit={() => {
		if (onchanged) onchanged();
		provisional.reload();
	}}
/>
