export function inboxOwnsKey(target: EventTarget | null, allowPage = false) {
  const element = target instanceof Element ? target : document.activeElement
  if (!(element instanceof HTMLElement) || element.isContentEditable ||
    element.closest('input, textarea, select, [contenteditable=true], [role=textbox], [role=searchbox], [data-embedded-review]')) return false
  if (document.querySelector(':is(dialog[open], [role=dialog], [role=alertdialog], [role=menu], [role=listbox], [aria-modal=true]):not([hidden], [data-state=closed])')) return false
  return (allowPage && element === document.body) || Boolean(element.closest('.flow-inbox__list-pane, .flow-inbox__detail, .flow-inbox-row'))
}
