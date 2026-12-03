# Tài liệu tổng đài PBX (td1.tekomi.vn)

Bộ tài liệu này mô tả phần tổng đài đa tenant được xây trên nền
[custompbx](https://github.com/custompbx/custompbx) + FreeSWITCH, đặt sau
OpenSIPS SBC. Mọi thông tin nhạy cảm (mật khẩu, khóa, token, IP quản trị)
**không** nằm trong repo; xem ghi chú riêng của người vận hành.

| File | Nội dung |
|---|---|
| [ARCHITECTURE-AND-PHASES.md](ARCHITECTURE-AND-PHASES.md) | Kiến trúc, thành phần, các pha phát triển (nhánh Git), vai trò và phân quyền, giới hạn tenant |
| [INBOUND-CALL-FLOW.md](INBOUND-CALL-FLOW.md) | Luồng cuộc gọi vào, cơ chế đánh thức app (push), dialplan đổ chuông ext 1099 |
| [OPERATIONS-RUNBOOK.md](OPERATIONS-RUNBOOK.md) | Vận hành: triển khai, sao lưu, firewall, SSH, kiểm tra sự cố, hoàn tác |
| [KNOWN-ISSUES-AND-TODO.md](KNOWN-ISSUES-AND-TODO.md) | Tồn đọng, rủi ro, việc chưa làm, quyết định đang chờ |
| [vpn-enroll-api.md](vpn-enroll-api.md) | API cấp VPN WireGuard cho app miPhone |

Trạng thái ghi theo ngày **2026-12-03**. Tài liệu mô tả đúng những gì đã được
kiểm tra trên hệ thống thật; chỗ nào chưa kiểm chứng thì ghi rõ.
