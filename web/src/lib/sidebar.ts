export const SIDEBAR_COLLAPSED_KEY = 'berth.sidebar.collapsed'

// Runs before first paint (like themeBootScript) so the prerendered shell skeleton already has the
// persisted rail width; without it the skeleton paints expanded and snaps to the rail on hydrate.
export const sidebarBootScript = `(function(){try{if(localStorage.getItem('${SIDEBAR_COLLAPSED_KEY}')==='true')document.documentElement.dataset.sidebar='rail'}catch(e){}})()`

export function setSidebarRootAttr(rail: boolean) {
  if (typeof document === 'undefined') return
  if (rail) document.documentElement.dataset.sidebar = 'rail'
  else delete document.documentElement.dataset.sidebar
}
