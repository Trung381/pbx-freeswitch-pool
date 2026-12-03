# Sổ tay vận hành

Không có mật khẩu, khóa hay token trong tài liệu này. Thông tin đăng nhập nằm ở ghi chú riêng
của người vận hành (ngoài repo).

## 1. Truy cập

- SSH vào VPS bằng cổng riêng (không phải 22). Luật firewall giới hạn **15 kết nối SSH mới mỗi
  60 giây cho mỗi IP nguồn**. Quá ngưỡng thì các kết nối mới bị bỏ cho tới khi ngưỡng giảm.
  Các lần bị chặn **không** làm kéo dài thời gian chặn. Nhiều người/phiên cùng một IP công cộng
  dễ chạm ngưỡng: gom lệnh vào ít kết nối hơn.
- Nếu bị khóa mà vẫn cần vào: dùng console của nhà cung cấp VPS, chạy
  `echo / > /proc/net/xt_recent/sshbrute` để xóa bộ đếm.
- Giao diện quản trị: `https://td1.tekomi.vn/pbx-admin/` (người dùng cuối:
  `/pbx-admin/portal/`); giao diện gốc custompbx: `/cweb/` (tài khoản riêng).

## 2. Firewall (default-deny)

Script: `deployment/phase2c/host-scripts/pbx-firewall.sh`, cài ở `/usr/local/sbin/pbx-firewall.sh`,
chạy lúc khởi động bằng `pbx-firewall.service` (sau Docker). Script idempotent.

| Cổng | Chính sách |
|---|---|
| SSH (riêng), 80, 443 | Mở (SSH có giới hạn tốc độ) |
| 5060 UDP/TCP | Mở, giới hạn 30 gói/giây mỗi IP (UDP), 30 kết nối mỗi IP (TCP) |
| 5061 TCP (SIP TLS) | Mở |
| 5080 (trunk nhà cung cấp) | **Chỉ IP nhà cung cấp** (mảng `PROVIDERS` trong script) |
| RTP: 10000-10999/udp (rtpengine), 16384-16399/udp (FreeSWITCH) | Mở |
| TURN 3478/5349, 49160-49200/udp | Mở (chưa chắc có dùng; nên đóng nếu không dùng WebRTC của custompbx) |
| 51820/udp (WireGuard) | Mở |
| Giao diện custompbx 8080-8082 | **Đóng** từ internet; nginx proxy qua loopback |
| Mọi cổng khác | Chặn; giao diện wg0 và mạng Docker được tin cậy |

**Khi sửa firewall luôn dùng cơ chế tự hoàn tác** để không tự khóa mình:

```bash
iptables-save > /root/ipt-pre.rules
rm -f /root/fw-confirm
nohup bash -c 'sleep 150; [ -f /root/fw-confirm ] || iptables-restore < /root/ipt-pre.rules' >/dev/null 2>&1 &
/usr/local/sbin/pbx-firewall.sh
# kiểm tra bằng một kết nối SSH MỚI, rồi:
touch /root/fw-confirm
```

Thêm IP nhà cung cấp trunk mới: sửa mảng `PROVIDERS` rồi chạy lại script; đồng thời thêm IP đó vào điều
kiện trunk trong `deployment/opensips/opensips.cfg` (`# 1. Trusted trunk ingress`).

## 3. Triển khai tenant-admin-api

```bash
cd deployment/phase2c/tenant-admin-api
docker build --network host -t tenant-admin-api:<tag> .     # cần --network host (bridge bị timeout tải module Go)
docker rm -f tenant-admin-api
docker run -d --name tenant-admin-api --restart always --network host \
  --cap-add NET_ADMIN --cap-add CHOWN --cap-add FOWNER \
  -e LISTEN_ADDR=127.0.0.1:8088 -e DATABASE_URL=… -e ESL_HOST=<IP container FreeSWITCH> \
  -e FS_UID=999 -e FS_GID=999 \
  -v pbx-freeswitch-pool_freeswitch-recordings:/var/lib/freeswitch/recordings \
  -v /etc/wireguard:/etc/wireguard -v /etc/pbx:/etc/pbx:ro \
  tenant-admin-api:<tag>
```

Container này **không** chạy bằng compose. Biến môi trường thật nằm trên VPS (không có trong repo).
`--network host` cần để quản lý WireGuard; vì vậy không phân giải được tên `freeswitch-host`, phải dùng IP.
Mỗi phase có file SQL tương ứng trong `deployment/phase2c/` (`05_…` đến `11_…`); chạy theo thứ tự
trước khi chạy bản mới. Luôn **sao lưu DB trước**:

```bash
docker exec postgres-host pg_dump -U custompbx custompbx > /root/backup-<phase>-$(date +%s).sql
```

Sau khi sửa dữ liệu dialplan/directory bằng SQL: `docker restart custompbx-host` (khoảng 2 giây, nạp lại cache).

## 4. Đổi mật khẩu tài khoản quản trị (superadmin/tenant_admin)

```sql
update tenant_users set password_hash = crypt('MẬT_KHẨU_MỚI', gen_salt('bf', 12)) where username = '<tên>';
delete from tenant_sessions;   -- buộc đăng nhập lại
```

Mật khẩu của `/cweb/` nằm ở bảng `web_users` (cột `key` là bcrypt); sửa xong cần
`docker restart custompbx-host` và xóa `web_users_tokens`.

## 5. Kiểm tra trạng thái

```bash
docker ps --format '{{.Names}} {{.Status}}'
docker exec freeswitch-host fs_cli -H freeswitch-host -p <mật khẩu ESL> -x 'sofia status'
docker exec freeswitch-host fs_cli -H freeswitch-host -p <mật khẩu ESL> -x 'sofia status gateway'
docker exec freeswitch-host fs_cli -H freeswitch-host -p <mật khẩu ESL> -x 'sofia status profile internal reg 1099'
docker exec opensips-host opensips-cli -x mi ds_list        # nhóm đích dispatcher (id 1 nội bộ, id 2 trunk)
echo | openssl s_client -connect td1.tekomi.vn:5061 -servername td1.tekomi.vn | grep Verif
wg show wg0
```

Trunk dùng xác thực theo IP (`register=false`) luôn hiện trạng thái `NOREG`; tình trạng thật là kết quả
OPTIONS ping (cột `Ping Time`, và `Status UP/DOWN` ở trang quản trị).

## 6. Ghi âm

- Dialplan ghi vào `…/recordings/tenant_<id>/<ngày>/<uuid>.wav`; sau cuộc gọi, file được đẩy lên MinIO
  (bucket `pbx-recordings`, khóa `pbx/recordings/YYYY/MM/DD/<uuid>.wav`) và xóa khỏi đĩa.
- Xem nhanh: liệt kê file trong volume `pbx-freeswitch-pool_minio-data` (`…/pbx-recordings/pbx/recordings/`).
- Tenant-admin-api (từ Phase 2l) đọc ghi âm từ MinIO qua bảng `cdr` và dọn dẹp mỗi giờ theo
  hạn mức/số ngày giữ của tenant; có nút chạy thử (dry-run) và chạy thật ở trang quản trị.
  Container cần biến `PBX_MINIO_ENDPOINT` (IP container MinIO, vì chạy `--network host` nên không phân giải được tên `minio`),
  `PBX_MINIO_BUCKET`, `PBX_MINIO_PREFIX`, khóa truy cập và bí mật (lấy từ `.env`, không nằm trong git).

## 7. Backup và dọn đĩa

- Backup DB ở `/root/backup-*.sql` (khoảng 0,3–1,5 GB mỗi file). Giữ bản mới nhất, xóa bản cũ.
- Dọn thêm: `docker builder prune -af`, `journalctl --vacuum-size=200M`.
- Các IP quét liên tục gửi INVITE ra số quốc tế (gian lận cước) bị FreeSWITCH từ chối nhưng làm nhiễu
  log; có thể chặn ở firewall.
