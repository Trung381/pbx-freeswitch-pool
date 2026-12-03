# Luồng cuộc gọi vào và đổ chuông ext 1099

## 1. Đường đi

```
Nhà mạng (oneconnect) ──5080──► OpenSIPS (SBC) ──15080──► FreeSWITCH (profile external)
   dialplan public: inbound_02899962638 / inbound_02483801899
        ├─ pre_answer, ghi âm (record_session → tenant_1/<ngày>/<uuid>.wav)
        └─ transfer 1099 XML default
   dialplan default: Local_Extension  (regex ^(10[0-9]{2})$)
        1. set hangup_after_bridge=true
        2. set originate_timeout=45
        3. lua  (đoạn "đánh thức & chọn cách đổ chuông", mô tả bên dưới)
        4. bridge user/$1@td1.tekomi.vn
```

Số 02899962638 và 02483801899 đổ chuông ext 1099; số 0963100026 chuyển tới callbot qua trunk
riêng (hiện lỗi phía nhà cung cấp).

## 2. Vấn đề đã gặp (2026-12-03)

Trước đây bước 3 luôn chờ app báo "sẵn sàng" tối đa 12 giây (120 × 0,1 giây) mỗi khi
gateway push còn sống, bất kể ext đã có thiết bị đăng ký sẵn hay chưa. Trong lúc chờ,
người gọi nghe **im lặng** nên thường cúp trước khi 1099 kịp đổ chuông (log FreeSWITCH
ghi `ORIGINATOR_CANCEL` sau khoảng 4–11 giây).

## 3. Logic mới

Đoạn Lua (action id 42 của extension `Local_Extension`, ngữ cảnh `default`):

1. Đếm các thiết bị đang đăng ký của ext bằng
   `sofia status profile internal reg <ext>`:
   - Contact có `pn-prid` → **thiết bị push** (iPhone/Android dùng PushKit/FCM).
   - Contact còn lại → **thiết bị sống** (Zoiper, máy bàn…).
2. Đặt `ringback` / `transfer_ringback` = `%(1000,3000,425)` để người gọi nghe nhạc chuông
   khi lệnh `bridge` đang đổ chuông.
3. Nếu gateway push còn sống (biến toàn cục `miphone_gw_hb` mới hơn 30 giây):
   - Luôn bắn sự kiện `CUSTOM miphone::wake` để gateway gửi push đánh thức app.
   - **Chỉ chờ** khi ext **không có thiết bị sống** nào: chờ tối đa **5 giây** cho tới khi
     gateway đặt `miphone_ready`, và trong lúc chờ phát tiếng chuông (425 Hz, 1 giây mỗi 4 giây)
     để người gọi không nghe im lặng.
   - Nếu đã có thiết bị sống: **đổ chuông ngay**, không chờ.
4. Ghi log `miphone-wake user=<ext> live=<n> push=<n>` để kiểm tra.

Lưu ý: nếu ext chỉ có iPhone (push) và app cần hơn 5 giây để đăng ký lại, cuộc gọi
có thể bị `USER_NOT_REGISTERED`. Nếu gặp tình huống này nhiều thì nâng 5000 lên 8000 trong đoạn Lua.

Mã SQL áp dụng nằm ở `deployment/phase2c/fix-wake-dialplan.sql`. Sau khi chạy phải khởi động
lại `custompbx-host`. Bản sao lưu đoạn Lua cũ nằm ở `/root/backup-dialplan-action42-*.txt` trên VPS.

Cách hoàn tác: ghi lại nội dung cũ vào `dialplan_actions` id 42 rồi khởi động lại `custompbx-host`.

## 4. Gateway push (`miphone-pushgw`)

- Nghe sự kiện `sofia::register`, `sofia::unregister`, `miphone::wake` qua ESL.
- Lưu token đăng ký (APNs/FCM) trong file `tokens.json`; đặt heartbeat `miphone_gw_hb` mỗi 10 giây.
- Khi nhận `miphone::wake`: gửi push, chờ thiết bị đăng ký lại (tối đa `waitMs` = 10 giây),
  rồi đặt biến `miphone_ready` trên kênh cuộc gọi.
- Lỗi đã sửa (2026-12-03): token cũ của bản build trước giữ tiền tố team giả, làm topic APNs sai
  (`TopicDisallowed`). Topic hiện luôn bỏ phân đoạn đầu của `pn-param`, và token được lưu lại
  khi `prid`, `param` hoặc `provider` thay đổi.
- Cần làm thêm: ghi log ở mọi nhánh của `onWake` và luôn đặt `miphone_ready`
  (không token, push lỗi, hết giờ, ngoại lệ) để dialplan không phải chờ trọn thời gian.

## 5. Kiểm tra nhanh khi cuộc gọi vào không đổ chuông

1. OpenSIPS có thấy INVITE từ trunk không:
   `docker logs --since 10m opensips-host | grep "inbound trunk"`.
2. FreeSWITCH có xử lý `->02899962638` rồi `->1099` không (xem `Processing …`).
3. Ext 1099 có đăng ký không: `sofia status profile internal reg 1099`.
4. Dòng `miphone-wake … live= push=` có xuất hiện không; log gateway
   `docker logs --since 10m miphone-pushgw`.
5. Người gọi có cúp sớm không (`ORIGINATOR_CANCEL`) và sau bao lâu.
