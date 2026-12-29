// Меню CableDisk. Стан телефонів читає зі state.json, стан Switch зі switch.json.
// Запускає його phone/loader.js; команди для телефонів ідуть у stdout програмі.
var statePath, statusItem, ctl, last = null, cmds = [], roots = [];
var switchPath, lastSwitch = null, helper = null, helperIn = null, dead = false;

function send(s) {
  $.NSFileHandle.fileHandleWithStandardOutput.writeData($(s + '\n').dataUsingEncoding(4));
}

function toSwitch(c) {
  if (helperIn) helperIn.writeData($(c + '\n').dataUsingEncoding(4));
}

function startHelper(bundle, switchPath) {
  helper = $.NSTask.alloc.init;
  var pipe = $.NSPipe.pipe;
  helper.launchPath = $(bundle + '/Contents/MacOS/SwitchDisk');
  helper.arguments = $([switchPath]);
  helper.standardInput = pipe;
  helper.launch;
  helperIn = pipe.fileHandleForWriting;
}

function panel(files, title, button, root) {
  var p = $.NSOpenPanel.openPanel;
  p.canChooseFiles = files;
  p.canChooseDirectories = true;
  p.allowsMultipleSelection = files;
  p.message = title;
  p.prompt = button;
  if (!files) p.directoryURL = $.NSURL.fileURLWithPath($('~/Phones/' + root).stringByExpandingTildeInPath);
  if (Number(p.runModal) !== 1) return null;
  return ObjC.unwrap(p.URLs).map(function (u) { return ObjC.unwrap(u.path); });
}

// Finder не копіює на такий диск файли понад 4 ГБ, тому надсилаємо самі.
function pick(root) {
  $.NSApplication.sharedApplication.activateIgnoringOtherApps(true);
  var files = panel(true, 'Що надіслати на «' + root + '»?', 'Далі');
  if (!files) return;
  var to = panel(false, 'Куди? Обери папку на диску «' + root + '»', 'Надіслати', root);
  if (!to) return;
  var job = 'send ' + JSON.stringify({ to: to[0], files: files });
  if (root === 'Switch') toSwitch(job); else send(job);
}

function rebuild(st, info) {
  var sw = info.state;
  var menu = $.NSMenu.alloc.init;
  menu.autoenablesItems = false;
  cmds = [];
  roots = [];
  function add(title, cmd, on) {
    var it = $.NSMenuItem.alloc.initWithTitleActionKeyEquivalent(title, 'act:', '');
    it.target = ctl;
    it.tag = cmds.length;
    it.enabled = !!cmd;
    if (on) it.state = 1;
    cmds.push(cmd || '');
    menu.addItem(it);
  }
  function pickFor(root) { roots.push(root); return 'pick ' + (roots.length - 1); }
  function line() { menu.addItem($.NSMenuItem.separatorItem); }

  if (st.status) add(st.status);
  if (!st.status && !st.phones.length && sw === 'none') add('Під’єднай телефон або Switch кабелем');
  st.phones.forEach(function (p) {
    if (p.state === 'ready') {
      if (p.note) add(p.note);
      add('Відкрити «' + p.name + '»', 'open ' + p.serial);
      add('Надіслати файли на «' + p.name + '»…', p.sending ? '' : pickFor(p.name));
      add('Вийняти «' + p.name + '»', p.sending ? '' : 'eject ' + p.serial);
    } else if (p.state === 'connecting' || p.state === 'authorizing') {
      add('Під’єдную телефон…');
    } else if (p.state === 'ejected') {
      add('Підключити «' + p.name + '» знову', 'open ' + p.serial);
    } else if (p.state === 'error') {
      add('«' + p.name + '»: помилка, спробувати ще раз', 'open ' + p.serial);
    } else if (p.state === 'unauthorized') {
      add('Натисни «Дозволити» на телефоні');
    } else if (p.state === 'locked') {
      add('«' + p.name + '»: розблокуй екран телефону');
    } else {
      add('Телефон не відповідає, перепід’єднай кабель');
    }
  });
  if (sw === 'ready') {
    if (info.note) add(info.note);
    add('Відкрити «Switch»', '@open');
    add('Надіслати файли на «Switch»…', info.sending ? '' : pickFor('Switch'));
    add('Вийняти «Switch»', info.sending ? '' : '@eject');
  } else if (sw === 'ejected') {
    add('Підключити «Switch» знову', '@open');
  } else if (sw === 'waiting') {
    add('Switch: відкрий DBI і запусти MTP Responder');
  } else if (sw === 'connecting') {
    add('Switch: під’єдную…');
  } else if (sw === 'busy') {
    add('Switch зайнятий: закрити Android File Transfer', '@free');
  } else if (sw === 'error') {
    add('Switch не відповідає, перезапусти MTP Responder');
  }
  line();
  add('Запускати при вході в систему', 'login', st.login);
  add('Як підготувати пристрій…', 'help');
  add('Відкрити журнал', 'log');
  line();
  add('Завершити CableDisk', 'quit');
  statusItem.menu = menu;
}

function read(p) { return ObjC.unwrap($.NSString.stringWithContentsOfFileEncodingError($(p), 4, null)); }

function tick() {
  if (Number($.getppid()) === 1) { $.NSApplication.sharedApplication.terminate(null); return; }
  var s = read(statePath), w = read(switchPath) || '{"state":"none"}';
  if (helper && !helper.isRunning) w = '{"state":"none"}';
  if (!s || (s === last && w === lastSwitch)) return;
  last = s; lastSwitch = w;
  rebuild(JSON.parse(s), JSON.parse(w));
}

function start(state, bundle) {
  statePath = state;
  switchPath = statePath.replace(/[^\/]*$/, 'switch.json');
  var app = $.NSApplication.sharedApplication;
  app.setActivationPolicy(1);
  ObjC.registerSubclass({
    name: 'CableDiskController',
    methods: {
      'act:': { types: ['void', ['id']], implementation: function (sender) {
        var c = cmds[Number(sender.tag)];
        if (!c) return;
        if (c.indexOf('pick ') === 0) pick(roots[Number(c.slice(5))]); else if (c[0] === '@') toSwitch(c.slice(1)); else send(c);
      } },
      'tick:': { types: ['void', ['id']], implementation: function (t) { tick(); } }
    }
  });
  ctl = $.CableDiskController.alloc.init;
  statusItem = $.NSStatusBar.systemStatusBar.statusItemWithLength(-1);
  var img = $.NSImage.imageWithSystemSymbolNameAccessibilityDescription('cable.connector', 'CableDisk');
  if (img && !img.isNil()) statusItem.button.image = img;
  else statusItem.button.title = '🔌';
  startHelper(bundle, switchPath);
  tick();
  $.NSTimer.scheduledTimerWithTimeIntervalTargetSelectorUserInfoRepeats(1, ctl, 'tick:', null, true);
  app.run;
}
