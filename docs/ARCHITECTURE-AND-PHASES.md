# Kiến trúc và các pha phát triển

## 1. Thành phần

```
Internet
  │  SIP 5060 (UDP/TCP)  SIP TLS 5061  trunk 5080 (chỉ IP nhà cung cấp)
  ▼
OpenSIPS 3.6 (SBC)  ──────── rtpengine (host, RTP 10000-10999/udp, SRTP ↔ RTP)
  │  nội bộ 15060 (client) / 15080 (trunk)
  ▼
FreeSWITCH + custompbx  ── PostgreSQL (db custompbx, db opensips)
  │                         MinIO (bucket pbx-recordings, ghi âm)
  ├─ tenant-admin-api  (Go, :8088, sau nginx /pbx-admin/)
  ├─ miphone-pushgw    (Node, đánh thức app iOS/Android qua APNs/FCM)
  └─ webhook-dispatcher, observability (Prometheus/Grafana/Loki…)

WireGuard wg0  10.99.0.0/24 (UDP 51820) – VPN tùy chọn cho app bản "vpn"
nginx (host) – 80/443, /pbx-admin/ → :8088, /cweb/ → giao diện gốc custompbx
```

- Domain: `td1.tekomi.vn` (chứng chỉ Let's Encrypt, tự gia hạn, có hook nạp lại OpenSIPS).
- custompbx cache dữ liệu trong bộ nhớ: **sau khi sửa DB bằng tay phải khởi động lại
  container `custompbx-host`**. Một giá trị NULL trong cột của `dialplan_conditions`
  làm hỏng việc nạp dialplan.
- FreeSWITCH chạy bằng quyền root trong container. `fs_cli` cần
  `-H freeswitch-host -p <mật khẩu ESL>` vì event socket nghe theo tên host.
- Cổng nội bộ FreeSWITCH: 15060/15061/15080; OpenSIPS giữ 5060/5061/5080.

## 2. Mô hình đa tenant

- Mỗi tenant là một `directory_domain` của FreeSWITCH + một dòng trong bảng `tenants`.
- Tenant mặc định (id 1, domain `td1.tekomi.vn`) không giới hạn (mọi giới hạn = 0).
- Tenant demo (id 3, domain `demo.local`) dùng để thử nghiệm, có hạn mức nhỏ.
- Cuộc gọi vào theo số (DID) được gán cho tenant qua bảng `tenant_dids`.

### Giới hạn do superadmin đặt (cột trên `tenants`)

| Giới hạn | Cột |
|---|---|
| Số ext tối đa | `plan_extensions_max` |
| Phút gọi mỗi tháng | `plan_minutes_quota` |
| Số cuộc gọi mỗi tháng | `plan_calls_max` |
| Cuộc gọi đồng thời | `concurrent_max` |
| Số trunk, số IVR | `trunks_max`, `ivr_max` |
| Dung lượng file media (IVR) | `media_quota_bytes` |
| Chính sách gọi ra | `outbound_policy` (`open`, `vn-only`), `outbound_allow[]`, `outbound_deny[]` |
| Cho phép tự tạo trunk riêng | `allow_custom_trunk`, `allowed_shared_gateways[]` |
| Ghi âm: bật, hạn mức GB, số ngày giữ, kiểu tràn | `recording_enabled`, `recording_quota_bytes`, `recording_retention_days`, `recording_overflow` (`stop`/`rotate`), `cdr_retention_days` |
| VPN: số thiết bị | `vpn_peers_max` (0 = tắt) |
| Bắt buộc TLS | `require_tls` |
| Giám sát cuộc gọi | `monitoring_enabled`, `monitor_concurrent_max` |

Không có giá cước; chỉ có hạn mức sử dụng. Quota được chặn trong dialplan bằng
extension `tenant_quota_guard` (các hàm `tenant_can_place_call`, `tenant_outbound_allowed`…).

## 3. Vai trò và phân quyền

| Vai trò | Đăng nhập | Quyền |
|---|---|---|
| **superadmin** | `/pbx-admin/` | Tất cả: tạo/sửa/khóa tenant, giới hạn, DID, tài khoản admin, audit, dashboard toàn hệ thống, dọn ghi âm, bật VPN/giám sát cho tenant |
| **tenant_admin** | `/pbx-admin/` | Trong tenant của mình: ext, trunk riêng (có kiểm tra SSRF, trong hạn mức), IVR và file audio, dialplan **theo mẫu** (ext, số máy, voicemail, hangup, ivr), người dùng, webhook, CDR, dashboard, ghi âm, VPN, giám sát cuộc gọi (nếu bật) |
| **supervisor** | `/pbx-admin/` | Chỉ đọc trong tenant: dashboard, CDR, trạng thái trunk, ghi âm; nghe lén/thì thầm/chen vào nếu tenant bật giám sát; **không** ngắt cuộc gọi |
| **end user** (nhân viên) | `/pbx-admin/portal/` | Lịch sử cuộc gọi, trạng thái và danh bạ nội bộ, ghi âm **của ext mình**, kết nối VPN, đổi mật khẩu |

Chỉ superadmin chỉnh: SIP profile, ACL, module, mọi giới hạn ở bảng trên.
`/cweb/` là giao diện gốc của custompbx, dùng một tài khoản quản trị riêng (không
thuộc hệ vai trò trên); khách không có tài khoản này.

Phân quyền được thực thi ở backend (Go), không chỉ ẩn trên giao diện. Có audit log
(`audit_log`), khóa tài khoản sau 5 lần sai trong 15 phút, giới hạn tốc độ đăng nhập ở nginx,
mật khẩu bcrypt cost 12, cookie phiên.

## 4. Các pha phát triển (nhánh Git, theo thứ tự)

| Nhánh | Nội dung |
|---|---|
| `phase1-opensips` | Dựng OpenSIPS làm SBC trước FreeSWITCH, rtpengine, dispatcher |
| `phase2-multitenant` | Khung đa tenant, quota guard ban đầu |
| `phase2c-tenant-mgmt` | tenant-admin-api, RBAC, quota guard dialplan |
| `phase2d-tenant-mgmt` | Audit, quản lý admin, CRUD ext, dashboard, portal người dùng, vai trò supervisor |
| `phase2e-tenant-self-service` | Trunk tự phục vụ, dialplan theo mẫu, giới hạn, chặn tiền tố gọi ra |
| `phase2f-media-trunk-status` | Upload audio IVR (kiểm tra magic byte), huy hiệu trạng thái trunk |
| `phase2g-trunk-status-fix` | Huy hiệu trunk dựa trên OPTIONS ping (trunk xác thực theo IP không còn hiện đỏ sai) |
| `phase2h-recording-retention` | Ghi âm theo tenant, hạn mức, số ngày giữ, dọn dẹp tự động, trang "Vai trò & quyền" |
| `phase2i-tls-wireguard` | SIP TLS 5061 + SRTP, WireGuard, cấp VPN trên web, API enroll |
| `phase2j-monitoring` | `require_tls` chặn thật ở OpenSIPS; giám sát cuộc gọi trực tiếp, listen/whisper/barge/hangup |
| `phase2k-recording-perms` | Tạo thư mục ghi âm đúng chủ sở hữu, ghi âm cuộc gọi ra theo tenant |
| `phase2l-recording-minio` | Đọc/nghe/xóa/dọn ghi âm từ MinIO qua CDR; giao diện Recordings theo trường CDR mới |
| `wip-observability` | Bản nháp quan sát hệ thống (chưa dùng) |
| `docs/pbx-overview` | Bộ tài liệu này |

`main` chưa bị thay đổi (là bản fork gốc).

## 5. Kết nối softphone

| Cách | Cổng | Mã hóa | Ghi chú |
|---|---|---|---|
| UDP | 5060 | Không | Mặc định cũ |
| TCP | 5060 | Không | |
| **TLS + SRTP** | 5061 | Có (chứng chỉ hợp lệ cho `td1.tekomi.vn`, TLS 1.2+) | Khuyến nghị |
| VPN (WireGuard) rồi SIP TCP/UDP | 10.99.0.1:5060 | Trong đường hầm | Dùng domain `td1.tekomi.vn`, địa chỉ máy chủ `10.99.0.1`; **không** dùng TLS trong VPN (sai tên chứng chỉ) |

Đăng nhập bằng SIP digest: username = số ext, mật khẩu của ext, domain =
`td1.tekomi.vn` (hoặc domain của tenant, ví dụ `demo.local` kèm outbound proxy
`td1.tekomi.vn`). Mật khẩu SIP lưu dạng văn bản trong DB để FreeSWITCH xác thực digest.

Tenant có `require_tls = true` sẽ nhận lỗi **426** khi đăng ký/gọi bằng UDP/TCP thường
từ internet. VPN (10.99.x.x), trunk nhà cung cấp và kết nối nội bộ Docker được miễn.

## 6. App miPhone (fork Linphone, GPLv3)

Ba bản build (Android và iOS) để nộp store theo phương án dự phòng:

| Bản | Nội dung |
|---|---|
| `std` | UDP/TCP như cũ, không code VPN |
| `tls` | SIP TLS 5061 + SRTP bắt buộc, không code VPN |
| `vpn` | Như `tls` + WireGuard nhúng, nút bật/tắt, nhập cấu hình bằng mã/QR |

Repo công khai: `Tekomi-Technology/miphone-android`, `Tekomi-Technology/miphone-ios`
(nhánh `variants`). Bản `vpn` dùng application id/bundle id riêng.

## 7. Ghi âm

- Dialplan ghi âm cuộc gọi vào theo số và cuộc gọi ra qua trunk, đường dẫn
  `…/recordings/tenant_<id>/<yyyy-mm-dd>/<uuid>.wav`.
- Uploader là chính `custompbx-host` (`src/custompbx/recordingstore/store.go`): đọc bảng `cdr`
  có `recording_status` là `local`/`pending`/`failed`, đẩy file `<uuid>.wav` lên **MinIO** (bucket
  `pbx-recordings`, khóa `pbx/recordings/YYYY/MM/DD/<uuid>.wav`, ngày theo giờ UTC của file), ghi
  `recording_object_key`, `recording_size_bytes`, `recording_uploaded_at`, đặt `recording_status='uploaded'`
  rồi xóa bản trên đĩa. Khóa **không chứa tenant**; uploader không phụ thuộc vào đường dẫn `record_path`.
- Từ Phase 2l, tenant-admin-api **đọc ghi âm từ MinIO qua bảng `cdr`** (có `tenant_id`): liệt kê (lọc theo ngày, ext),
  stream/tải có Range (206), xóa (xóa object và đặt `recording_status='deleted'`), tính dung lượng đã dùng, hạn mức
  GB (kiểu `stop`/`rotate`), số ngày giữ và dọn dẹp mỗi giờ. Người dùng cuối (portal) chỉ thấy ghi âm có
  caller hoặc destination là ext của mình.
- Tenant-admin-api dùng tài khoản MinIO có sẵn của stack (đọc/ghi bucket `pbx-recordings`) qua biến môi trường
  `PBX_MINIO_*`. Có thể tạo tài khoản chỉ đọc riêng cho chặt hơn.
- Cuộc gọi nội bộ giữa các ext **chưa** được ghi âm.
