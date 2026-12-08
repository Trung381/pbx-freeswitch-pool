# Tồn đọng, rủi ro và việc chưa làm

Cập nhật: 2026-12-03.

## Rủi ro bảo mật còn mở

1. **Mật khẩu yếu**: các ext 1001–1004 vẫn dùng mật khẩu `1234` (1004 trống). Hệ thống đang bị dò mật khẩu
   từ internet (hơn 38.000 lượt thử). Cần đổi mật khẩu và/hoặc giới hạn đăng ký sai trong OpenSIPS (pike/htable).
2. **Kẻ quét gửi INVITE ra số quốc tế** (dạng gian lận cước) từ một vài IP cố định; FreeSWITCH từ chối hết nhưng nên chặn
   hẳn ở firewall.
3. **SSH nhận mật khẩu root**: nên chuyển sang khóa SSH và tắt đăng nhập mật khẩu.
4. **Cổng TURN/STUN (3478/5349, 49160-49200/udp)** đang mở; đóng nếu không dùng WebRTC của custompbx.
5. Mật khẩu của role DB `opensips` từng bị ghi cứng trong `deployment/multitenant/pg_exporter_queries.yaml` (đã nằm
   trong lịch sử Git công khai); nên đổi mật khẩu role đó và đưa vào biến môi trường.

## Tính năng hoặc lỗi đang chờ

| Hạng mục | Tình trạng |
|---|---|
| Ghi âm: giao diện, hạn mức, dọn dẹp đọc từ MinIO | Đã làm ở Phase 2l (backend và giao diện đã triển khai). **Chưa ai nghe thử trong giao diện** bằng đăng nhập thật; kiểm tra bằng tay: `/pbx-admin/` → Tenants → Default Tenant → Recordings → ▶ |
| Bảng `tenant_recordings` và endpoint quét đĩa của Phase 2h | Không còn dùng; giữ để migration còn hoàn tác được, có thể bỏ sau |
| Ghi âm cuộc gọi **nội bộ** giữa các ext | Chưa làm (cờ `recording_enabled` đã có nhưng chưa có đường dialplan) |
| Gateway push `miphone-pushgw`: sự kiện `CUSTOM miphone::wake` từ dialplan không tới gateway (từng hoạt động ngày 2026-12-03); đã thêm log và luôn đặt `miphone_ready` | **Chưa xong.** Chưa có cuộc gọi nào đánh thức app qua FCM/APNs đầu-cuối; người duyệt store cần để app mở hoặc dùng 9197 |
| Đồng hồ Zoiper vẫn đếm sau khi người gọi cúp | Chưa chứng minh được; FreeSWITCH đã kết thúc và gửi BYE; cần bắt gói tin khi thử lại |
| Giám sát cuộc gọi: thông báo cho bên bị nghe, lời nhắc cho supervisor, báo lỗi khi supervisor chưa đăng ký | Chờ quyết định (một số quy định yêu cầu thông báo) |
| Hộp thoại cảnh báo trước khi bật `require_tls` (liệt kê thiết bị còn dùng UDP/TCP) | API `registrations-insecure` đã có; chưa có giao diện |
| Trunk callbot (số 0963100026) | Lỗi phía nhà cung cấp (OPTIONS không trả lời); cần họ whitelist IP hoặc xử lý sự cố |
| Cuộc gọi thật qua TLS+SRTP và qua VPN | Máy chủ đã sẵn sàng; chưa ai thử bằng điện thoại thật |
| Bản iOS `vpn` được Apple duyệt | Chưa nộp; rủi ro bị từ chối (app VPN yêu cầu tài khoản tổ chức và khai báo). Bản `std`/`tls` là dự phòng |
| Supervisor xem cuộc gọi trực tiếp: tự động resample WAV, nhúng Grafana theo tenant | Hoãn |
| VPS cũ đã chuyển đi | Đang tắt, **chưa xóa**; chỉ xóa khi chủ hệ thống xác nhận |

## Điểm cần nhớ khi chẩn đoán

- **Ghi âm không có trên đĩa** là bình thường: file được đẩy lên MinIO và xóa khỏi đĩa.
- **Cuộc gọi vào bị trễ trước khi đổ chuông**: xem [INBOUND-CALL-FLOW.md](INBOUND-CALL-FLOW.md).
- **Trunk xác thực IP hiện `NOREG`**: không phải lỗi; xem OPTIONS ping.
- **Sửa dialplan/DB mà không thấy hiệu lực**: quên `docker restart custompbx-host`.
- **Không thể SSH nhưng web vẫn vào được**: chạm giới hạn kết nối SSH của firewall; chờ vài chục giây
  không kết nối hoặc xóa bộ đếm qua console (xem OPERATIONS-RUNBOOK.md).

## Thay đổi chưa commit trong bản sao trên VPS (ghi chú)

Bản sao `/opt/pbx-freeswitch-pool` trên VPS có hai sửa đổi chưa commit do một phiên làm việc khác thêm
vào lúc 15:47 (giờ VPS) ngày 2026-12-03: thêm dải `49.213.78.90–92` (ghi chú trong code: "Zalo Cloud Connect") vào điều kiện trunk
tin cậy của `opensips.cfg` và mảng `PROVIDERS` của `pbx-firewall.sh` trong repo. Firewall đang chạy chưa có các IP
này. Xác minh nguồn gốc trước khi áp dụng.

## Sự cố vận hành đã gặp (2026-12-08)
- VPS 2 CPU bị quá tải (load 11–14, đọc đĩa 430 MB/s) do container `pbx-observability-tempo-1` (giới hạn bộ nhớ 192 MB, tự khởi động lại 17 lần). Đã dừng và tắt tự khởi động. Muốn bật lại phải nâng giới hạn bộ nhớ trước.
- Nhật ký cuộc gọi (CDR) của FreeSWITCH báo lỗi chèn khi biến kênh chứa ngoặc đơn hoặc ký tự không phải UTF-8 (`mod_cdr_pg_csv`); chỉ mất bản ghi CDR của cuộc gọi đó.
