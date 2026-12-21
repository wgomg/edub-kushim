<script>
	let { collapsed = false, controlsId, onToggleCollapse = () => {} } = $props();
</script>

<button
	type="button"
	class="inline-flex items-center gap-1.5 rounded border border-clay-800 px-2 py-1 text-[0.6875rem] text-parchment-500 transition-colors hover:border-clay-600 hover:text-parchment-300 focus-visible:ring-2 focus-visible:ring-gold-500 focus-visible:outline-none"
	aria-expanded={!collapsed}
	aria-controls={controlsId}
	onclick={onToggleCollapse}
>
	<svg
		class="size-3.5 transition-transform {collapsed ? '-rotate-90' : ''}"
		viewBox="0 0 16 16"
		fill="none"
		stroke="currentColor"
		stroke-width="1.4"
		stroke-linecap="round"
		stroke-linejoin="round"
		aria-hidden="true"
	>
		<path d="m4 6 4 4 4-4" />
	</svg>
	{collapsed ? 'Expand' : 'Collapse'}
</button>
