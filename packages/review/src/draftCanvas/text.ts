// Words on the draft canvas. They travel with the canvas, so an app that mounts it has nothing to translate.
const zhHant = {
  version: '第 {{n}} 版', versions: '版本', latest: '最新', views: '看法', all: '全部展開', page: '一頁一頁', seeAll: '看全部畫面',
  tools: '標記工具', circle: '圈', arrow: '箭頭', undo: '復原', zoomIn: '放大', zoomOut: '縮小', fit: '回到剛打開的大小',
  prev: '上一頁', next: '下一頁', pageOf: '{{n}} / {{total}}',
  hint: '用手指直接圈要改的地方，兩指可以移動', ask: '這裡要改什麼？', noText: '還沒寫要改什麼', mic: '用講的', remove: '刪除', done: '好了', close: '關閉',
  comments: '你的意見', empty: '在草稿上點一下，或圈出要改的地方。', overall: '整體還想說什麼（可不填）', attach: '附圖',
  send: '交給 AI 改', sendAll: '送出 {{n}} 個意見', sendOne: '送出意見', writeOverall: '寫整體意見', preparing: '正在準備圖…', review: '送出前看一遍',
  imageFailed: '草稿圖讀不到，意見還在這裡，請再按一次。', saveFailed: '意見暫時存不進這台裝置，請保持此頁開啟，仍可直接送出。', loadFailed: '草稿圖載入失敗', retry: '重試',
  changed: '這版改了什麼', previous: '上一版的意見', sentHere: '這一版送出的意見', newVersion: '第 {{n}} 版出來了', oldVersion: '這是第 {{n}} 版，只能看', seeLatest: '看最新版',
  consentTitle: '語音輸入會用到 OpenAI', consentLater: '先不要', consentAllow: '同意', micFailed: '麥克風沒有開，打字就好', limit: '一次最多 40 個意見，先送出再繼續。', notHeard: '沒有聽到內容', voiceFailed: '語音轉文字失敗',
};
export type DraftTextKey = keyof typeof zhHant;
type Texts = Record<DraftTextKey, string>;

const en: Texts = {
  version: 'Version {{n}}', versions: 'Versions', latest: 'Latest', views: 'View', all: 'All screens', page: 'One by one', seeAll: 'See all screens',
  tools: 'Marking tools', circle: 'Circle', arrow: 'Arrow', undo: 'Undo', zoomIn: 'Zoom in', zoomOut: 'Zoom out', fit: 'Reset zoom',
  prev: 'Previous screen', next: 'Next screen', pageOf: '{{n}} / {{total}}',
  hint: 'Circle what to change. Move with two fingers', ask: 'What should change here?', noText: 'Nothing written yet', mic: 'Speak', remove: 'Delete', done: 'Done', close: 'Close',
  comments: 'Your comments', empty: 'Tap the draft, or circle what should change.', overall: 'Anything else overall? (optional)', attach: 'Attach image',
  send: 'Ask AI to fix', sendAll: 'Send {{n}} comments', sendOne: 'Send comment', writeOverall: 'Write a comment', preparing: 'Preparing images…', review: 'Check before sending',
  imageFailed: 'The draft image could not be read. Your comments are still here; please try again.', saveFailed: 'Comments cannot be saved on this device right now. Keep this page open; you can still send them.', loadFailed: 'The draft image did not load', retry: 'Retry',
  changed: 'What changed in this version', previous: 'Comments on the previous version', sentHere: 'Comments sent on this version', newVersion: 'Version {{n}} is ready', oldVersion: 'This is version {{n}}, view only', seeLatest: 'See the latest',
  consentTitle: 'Voice input uses OpenAI', consentLater: 'Not now', consentAllow: 'Allow', micFailed: 'The microphone is off. You can type instead', limit: 'Up to 40 comments at a time. Send these first.', notHeard: 'Nothing was heard', voiceFailed: 'Speech could not be turned into text',
};
const ja: Texts = {
  version: '第 {{n}} 版', versions: 'バージョン', latest: '最新', views: '表示', all: 'すべて表示', page: '1画面ずつ', seeAll: 'すべての画面を見る',
  tools: '書き込みツール', circle: '囲む', arrow: '矢印', undo: '元に戻す', zoomIn: '拡大', zoomOut: '縮小', fit: '最初の大きさに戻す',
  prev: '前の画面', next: '次の画面', pageOf: '{{n}} / {{total}}',
  hint: '直したいところを指で囲む。2本指で移動', ask: 'ここをどう直しますか？', noText: 'まだ書かれていません', mic: '話して入力', remove: '削除', done: '完了', close: '閉じる',
  comments: 'あなたの意見', empty: '下書きをタップするか、直したいところを囲んでください。', overall: '全体について（任意）', attach: '画像を添付',
  send: 'AI に直してもらう', sendAll: '{{n}} 件の意見を送る', sendOne: '意見を送る', writeOverall: '全体への意見を書く', preparing: '画像を準備中…', review: '送る前に確認',
  imageFailed: '下書きの画像を読み込めません。意見は残っています。もう一度押してください。', saveFailed: '意見をこの端末に保存できません。このページを開いたままにしてください。送信はできます。', loadFailed: '下書きの画像を読み込めませんでした', retry: '再試行',
  changed: 'この版で変わったこと', previous: '前の版への意見', sentHere: 'この版に送った意見', newVersion: '第 {{n}} 版ができました', oldVersion: '第 {{n}} 版です。閲覧のみ', seeLatest: '最新版を見る',
  consentTitle: '音声入力は OpenAI を使います', consentLater: '今はしない', consentAllow: '同意する', micFailed: 'マイクがオフです。文字で入力してください', limit: '一度に送れる意見は 40 件までです。先に送ってください。', notHeard: '音声が聞き取れませんでした', voiceFailed: '音声を文字にできませんでした',
};
const ko: Texts = {
  version: '버전 {{n}}', versions: '버전', latest: '최신', views: '보기', all: '모두 펼치기', page: '한 화면씩', seeAll: '모든 화면 보기',
  tools: '표시 도구', circle: '동그라미', arrow: '화살표', undo: '되돌리기', zoomIn: '확대', zoomOut: '축소', fit: '처음 크기로',
  prev: '이전 화면', next: '다음 화면', pageOf: '{{n}} / {{total}}',
  hint: '고칠 곳에 손가락으로 동그라미. 두 손가락으로 이동', ask: '여기를 어떻게 고칠까요?', noText: '아직 내용이 없습니다', mic: '말로 입력', remove: '삭제', done: '완료', close: '닫기',
  comments: '내 의견', empty: '초안을 누르거나 고칠 곳에 동그라미를 그리세요.', overall: '전체 의견 (선택)', attach: '이미지 첨부',
  send: 'AI에게 수정 요청', sendAll: '의견 {{n}}개 보내기', sendOne: '의견 보내기', writeOverall: '전체 의견 쓰기', preparing: '이미지 준비 중…', review: '보내기 전 확인',
  imageFailed: '초안 이미지를 읽을 수 없습니다. 의견은 그대로 있으니 다시 눌러 주세요.', saveFailed: '지금 이 기기에 의견을 저장할 수 없습니다. 이 페이지를 열어 두세요. 보내기는 가능합니다.', loadFailed: '초안 이미지를 불러오지 못했습니다', retry: '다시 시도',
  changed: '이 버전에서 바뀐 점', previous: '이전 버전 의견', sentHere: '이 버전에 보낸 의견', newVersion: '버전 {{n}}이 나왔습니다', oldVersion: '버전 {{n}}입니다. 보기만 가능합니다', seeLatest: '최신 버전 보기',
  consentTitle: '음성 입력은 OpenAI를 사용합니다', consentLater: '나중에', consentAllow: '동의', micFailed: '마이크가 꺼져 있습니다. 글로 입력하세요', limit: '한 번에 의견 40개까지 보낼 수 있습니다. 먼저 보내 주세요.', notHeard: '들린 내용이 없습니다', voiceFailed: '음성을 글로 바꾸지 못했습니다',
};
const vi: Texts = {
  version: 'Bản {{n}}', versions: 'Phiên bản', latest: 'Mới nhất', views: 'Cách xem', all: 'Tất cả màn hình', page: 'Từng màn hình', seeAll: 'Xem tất cả màn hình',
  tools: 'Công cụ đánh dấu', circle: 'Khoanh', arrow: 'Mũi tên', undo: 'Hoàn tác', zoomIn: 'Phóng to', zoomOut: 'Thu nhỏ', fit: 'Về kích thước ban đầu',
  prev: 'Màn hình trước', next: 'Màn hình sau', pageOf: '{{n}} / {{total}}',
  hint: 'Khoanh chỗ cần sửa. Dùng hai ngón để di chuyển', ask: 'Chỗ này cần sửa gì?', noText: 'Chưa viết gì', mic: 'Nói', remove: 'Xóa', done: 'Xong', close: 'Đóng',
  comments: 'Ý kiến của bạn', empty: 'Chạm vào bản nháp hoặc khoanh chỗ cần sửa.', overall: 'Ý kiến chung (không bắt buộc)', attach: 'Đính kèm ảnh',
  send: 'Nhờ AI sửa', sendAll: 'Gửi {{n}} ý kiến', sendOne: 'Gửi ý kiến', writeOverall: 'Viết ý kiến chung', preparing: 'Đang chuẩn bị ảnh…', review: 'Xem lại trước khi gửi',
  imageFailed: 'Không đọc được ảnh bản nháp. Ý kiến vẫn còn đây, hãy thử lại.', saveFailed: 'Hiện chưa lưu được ý kiến trên thiết bị này. Hãy giữ trang này mở; bạn vẫn có thể gửi.', loadFailed: 'Không tải được ảnh bản nháp', retry: 'Thử lại',
  changed: 'Bản này thay đổi gì', previous: 'Ý kiến cho bản trước', sentHere: 'Ý kiến đã gửi cho bản này', newVersion: 'Đã có bản {{n}}', oldVersion: 'Đây là bản {{n}}, chỉ xem', seeLatest: 'Xem bản mới nhất',
  consentTitle: 'Nhập bằng giọng nói dùng OpenAI', consentLater: 'Để sau', consentAllow: 'Đồng ý', micFailed: 'Micro đang tắt. Bạn có thể gõ chữ', limit: 'Mỗi lần tối đa 40 ý kiến. Hãy gửi trước.', notHeard: 'Không nghe thấy gì', voiceFailed: 'Không chuyển được giọng nói thành chữ',
};

export type DraftText = (key: DraftTextKey, values?: Record<string, string | number>) => string;

export function draftText(lang: string): DraftText {
  const code = lang.toLowerCase();
  const texts: Texts = code.startsWith('zh') ? zhHant : code.startsWith('ja') ? ja : code.startsWith('ko') ? ko : code.startsWith('vi') ? vi : en;
  return (key, values) => texts[key].replace(/\{\{(\w+)\}\}/g, (_, name: string) => String(values?.[name] ?? ''));
}
