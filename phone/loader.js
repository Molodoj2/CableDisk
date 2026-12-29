ObjC.import('Cocoa');
ObjC.bindFunction('getppid', ['int', []]);
function run(argv) {
  (0, eval)(ObjC.unwrap($.NSString.stringWithContentsOfFileEncodingError($(argv[0]), 4, null)));
  start(argv[1], argv[2]);
}
