#import <AppKit/AppKit.h>
#import <LocalAuthentication/LocalAuthentication.h>

// 0 = approved; 1 = cancelled/expired; 2 = unavailable/failed.
int approval_prompt(const char *utf8, int seconds) {
    @autoreleasepool {
        NSString *details = [NSString stringWithUTF8String:utf8];
        if (!details) return 2;
        NSDate *deadline = [NSDate dateWithTimeIntervalSinceNow:seconds];
        NSApplication *app = [NSApplication sharedApplication];
        [app setActivationPolicy:NSApplicationActivationPolicyAccessory];
        if (![app isRunning]) [app finishLaunching];
        [app activateIgnoringOtherApps:YES];
        NSAlert *alert = [[NSAlert alloc] init];
        [alert setAlertStyle:NSAlertStyleWarning];
        [alert setMessageText:@"GPTAdmin • Запрос прав администратора"];
        [alert setInformativeText:@"Проверьте команду и аргументы целиком. Подтверждение относится только к этому запуску. Отмена ничего не выполняет."];
        NSButton *accept = [alert addButtonWithTitle:@"Подтвердить через Touch ID"];
        [accept setKeyEquivalent:@""];
        NSButton *cancel = [alert addButtonWithTitle:@"Отмена"];
        [cancel setKeyEquivalent:@"\r"];
        NSScrollView *scroll = [[NSScrollView alloc] initWithFrame:NSMakeRect(0, 0, 570, 285)];
        [scroll setHasVerticalScroller:YES];
        [scroll setBorderType:NSBezelBorder];
        NSTextView *view = [[NSTextView alloc] initWithFrame:NSMakeRect(0, 0, 550, 285)];
        [view setEditable:NO]; [view setSelectable:YES];
        [view setFont:[NSFont monospacedSystemFontOfSize:12 weight:NSFontWeightRegular]];
        [view setTextContainerInset:NSMakeSize(10, 10)];
        [view setVerticallyResizable:YES]; [view setHorizontallyResizable:NO];
        [view setAutoresizingMask:NSViewWidthSizable];
        [[view textContainer] setWidthTracksTextView:YES];
        [view setString:details];
        [scroll setDocumentView:view]; [alert setAccessoryView:scroll];
        NSTimer *timer = [NSTimer timerWithTimeInterval:seconds repeats:NO block:^(NSTimer *unused) {
            (void)unused; [app abortModal];
        }];
        [[NSRunLoop mainRunLoop] addTimer:timer forMode:NSModalPanelRunLoopMode];
        NSModalResponse response = [alert runModal];
        [timer invalidate];
        if (response != NSAlertFirstButtonReturn || [deadline timeIntervalSinceNow] <= 0) return 1;

        LAContext *context = [[LAContext alloc] init];
        context.localizedFallbackTitle = @"";
        context.localizedCancelTitle = @"Отмена";
        context.touchIDAuthenticationAllowableReuseDuration = 0;
        NSError *error = nil;
        if (![context canEvaluatePolicy:LAPolicyDeviceOwnerAuthenticationWithBiometrics error:&error] || context.biometryType != LABiometryTypeTouchID) {
            return 2;
        }
        __block BOOL done = NO;
        __block BOOL granted = NO;
        [context evaluatePolicy:LAPolicyDeviceOwnerAuthenticationWithBiometrics
               localizedReason:@"Разрешить указанную административную команду один раз"
                           reply:^(BOOL success, NSError *authError) {
            (void)authError;
            dispatch_async(dispatch_get_main_queue(), ^{ granted = success; done = YES; });
        }];
        while (!done && [deadline timeIntervalSinceNow] > 0) {
            [[NSRunLoop mainRunLoop] runUntilDate:[NSDate dateWithTimeIntervalSinceNow:0.05]];
        }
        [context invalidate];
        return done && granted && [deadline timeIntervalSinceNow] > 0 ? 0 : 1;
    }
}


// The menu process is a user-session UI only. It never grants root itself.
@interface ApprovalMenuController : NSObject <NSApplicationDelegate>
@property(nonatomic, strong) NSStatusItem *statusItem;
@property(nonatomic, strong) NSMenuItem *testItem;
@property(nonatomic, assign) BOOL testing;
@end

@implementation ApprovalMenuController
- (void)applicationDidFinishLaunching:(NSNotification *)notification {
    (void)notification;
    self.statusItem = [[NSStatusBar systemStatusBar] statusItemWithLength:NSSquareStatusItemLength];
    NSStatusBarButton *button = self.statusItem.button;
    NSImage *symbol = [NSImage imageWithSystemSymbolName:@"lock.shield" accessibilityDescription:@"GPTAdmin Approval"];
    if (symbol) {
        symbol = [symbol imageWithSymbolConfiguration:[NSImageSymbolConfiguration configurationWithPointSize:15 weight:NSFontWeightMedium]];
        symbol.template = YES;
        button.image = symbol;
    } else {
        button.title = @"🔒";
    }
    button.toolTip = @"GPTAdmin Approval • Подтверждение административных команд";
    [button setAccessibilityLabel:@"GPTAdmin Approval"];
    NSMenu *menu = [[NSMenu alloc] initWithTitle:@"GPTAdmin Approval"];
    NSMenuItem *heading = [[NSMenuItem alloc] initWithTitle:@"GPTAdmin Approval 0.1.1" action:nil keyEquivalent:@""];
    heading.enabled = NO;
    [menu addItem:heading];
    [menu addItem:[NSMenuItem separatorItem]];
    NSMenuItem *ready = [[NSMenuItem alloc] initWithTitle:@"Локальное окно подтверждений готово" action:nil keyEquivalent:@""];
    ready.enabled = NO;
    [menu addItem:ready];
    self.testItem = [[NSMenuItem alloc] initWithTitle:@"Проверить Touch ID…" action:@selector(testTouchID:) keyEquivalent:@""];
    self.testItem.target = self;
    [menu addItem:self.testItem];
    [menu addItem:[NSMenuItem separatorItem]];
    NSMenuItem *quit = [[NSMenuItem alloc] initWithTitle:@"Выйти" action:@selector(terminate:) keyEquivalent:@"q"];
    quit.target = NSApp;
    [menu addItem:quit];
    self.statusItem.menu = menu;
}
- (void)testTouchID:(id)sender {
    (void)sender;
    if (self.testing) return;
    self.testing = YES;
    self.testItem.enabled = NO;
    int result = approval_prompt("Тест биометрии\n\nНикакие команды не выполняются.\nПрава root не запрашиваются.", 90);
    NSAlert *alert = [[NSAlert alloc] init];
    alert.messageText = result == 0 ? @"Touch ID работает" : (result == 1 ? @"Проверка отменена или истекла" : @"Touch ID недоступен");
    alert.informativeText = @"Это проверка только биометрии. Административные команды не выполнялись.";
    [alert addButtonWithTitle:@"OK"];
    [alert runModal];
    self.testing = NO;
    self.testItem.enabled = YES;
}
@end

static ApprovalMenuController *menuController;
int approval_menu(void) {
    @autoreleasepool {
        NSApplication *app = [NSApplication sharedApplication];
        [app setActivationPolicy:NSApplicationActivationPolicyAccessory];
        menuController = [[ApprovalMenuController alloc] init];
        app.delegate = menuController;
        [app run];
        return 0;
    }
}
