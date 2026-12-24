// Crew's service worker: shows what the daemon pushes (who waits on the human,
// and where), and a tap opens that message in Crew's window, or in a new one.
self.addEventListener('activate', e => e.waitUntil(clients.claim())); // the open page too, so a tap can take it to the room
self.addEventListener('push', e => {
  let m = {};
  try { m = e.data.json(); } catch {} // a push shows something, always: a phone stops those that show nothing
  e.waitUntil(self.registration.showNotification(m.title || 'Crew', {body: m.body || '', tag: m.tag, icon: '/icon.png', data: m.url || '/'}));
});
self.addEventListener('notificationclick', e => {
  e.notification.close();
  const to = e.notification.data || '/', url = new URL(to, self.location.origin).href;
  e.waitUntil((async () => {
    const [w] = await clients.matchAll({type: 'window', includeUncontrolled: true});
    if (!w) return clients.openWindow(url);
    await w.focus();
    // The page goes there itself, what is typed in it kept. One that does not answer, its login or hung, is loaded anew.
    const went = await new Promise(ok => {
      const {port1, port2} = new MessageChannel();
      port1.onmessage = () => ok(true);
      setTimeout(ok, 1500);
      w.postMessage({open: to}, [port2]);
    });
    if (!went) await w.navigate(url).catch(() => clients.openWindow(url));
  })());
});
// The browser renewed the subscription: the daemon gets the new one in place
// of the old, or the pushes go to an endpoint nobody reads. The fetches carry
// the page's cookie, same origin.
self.addEventListener('pushsubscriptionchange', e => e.waitUntil((async () => {
  let s = e.newSubscription;
  if (!s) {
    const {key} = await (await fetch('/api/push')).json();
    s = await self.registration.pushManager.subscribe({userVisibleOnly: true, applicationServerKey: key});
  }
  await fetch('/api/push', {method: 'POST', headers: {'content-type': 'application/json'}, body: JSON.stringify({...s.toJSON(), old: e.oldSubscription?.endpoint || s.endpoint})});
})()));
