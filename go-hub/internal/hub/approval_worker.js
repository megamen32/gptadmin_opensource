self.addEventListener('push',event=>{
  event.waitUntil(self.registration.showNotification('GPTAdmin',{
    body:'Open your inbox to review requests.',tag:'approvals'
  }));
});
self.addEventListener('notificationclick',event=>{
  event.notification.close();
  event.waitUntil(self.clients.openWindow(self.registration.scope));
});
