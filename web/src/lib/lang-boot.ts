/**
 * Runs from the shell's <head>: starts downloading the active language's catalog beside the
 * entry bundle instead of after it. scripts/pack-assets.mjs fills in the file names; without
 * them (vite dev) it does nothing.
 */
export const langBootScript = `(function(){var u="__BERTH_LANG_CHUNKS__";if(!u||typeof u!=='object')return;var l;try{l=localStorage.getItem('berth_lang')}catch(e){}var k=document.createElement('link');k.rel='modulepreload';k.href=Object.prototype.hasOwnProperty.call(u,l)?u[l]:u.zh;document.head.appendChild(k)})()`
